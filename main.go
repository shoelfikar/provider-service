package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/db"
	"github.com/shoelfikar/payment-shared/kit/rpc"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

// callers must name every method. One that is missing refuses everyone.
var callers = rpc.Callers{
	providerv1.ProviderService_SelectProvider_FullMethodName:    {"payment-service"},
	providerv1.ProviderService_CreateTransaction_FullMethodName: {"payment-service"},
	providerv1.ProviderService_FindTransactions_FullMethodName:  {"payment-service"},
	providerv1.ProviderService_FindRefunds_FullMethodName:       {"payment-service"},
	providerv1.ProviderService_CreateRefund_FullMethodName:      {"payment-service"},
	providerv1.ProviderService_ListRoutes_FullMethodName:        {"gateway-service"},
	providerv1.ProviderService_UpdateRoutes_FullMethodName:      {"gateway-service"},
	providerv1.ProviderService_ListAuditLogs_FullMethodName:     {"gateway-service"},
}

//go:embed migrations
var migrations embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	flush, err := telemetry.Start(ctx, "provider-service")
	if err != nil {
		log.Fatal(err)
	}
	defer flush()
	pool, err := db.Open(ctx, migrations)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	v, err := newVault(pool, os.Getenv("CREDENTIALS_KEY"))
	if err != nil {
		log.Fatal(err)
	}
	replace := slices.Equal(os.Args[1:], []string{"credentials", "store"})
	if len(os.Args) > 1 && !replace {
		log.Fatal("usage: provider-service [credentials store]")
	}
	adapters, stored, err := v.adapters(ctx, os.Getenv, replace)
	if err != nil {
		log.Fatal(err)
	}
	if replace {
		fmt.Printf("stored the credentials of: %s\nthey count after a restart of the service\n", strings.Join(stored, ", "))
		return
	}
	if len(stored) > 0 {
		slog.InfoContext(ctx, "stored the credentials of the environment", "providers", stored)
	}
	orders, err := providerOrders()
	if err != nil {
		log.Fatal(err)
	}
	table := routes{pool}
	if err := table.seed(ctx, initialRoutes(orders)); err != nil {
		log.Fatal(err)
	}
	s := &service{adapters: adapters, routes: table}
	if err := s.warnSkipped(ctx); err != nil {
		log.Fatal(err)
	}
	srv, err := newServer(s)
	if err != nil {
		log.Fatal(err)
	}
	web, err := net.Listen("tcp", ":8080")
	if err != nil {
		log.Fatal(err)
	}
	calls, err := net.Listen("tcp", ":9090")
	if err != nil {
		log.Fatal(err)
	}
	stopped := make(chan error, 2)
	go func() { stopped <- serve(ctx, web) }()
	go func() { stopped <- rpc.Serve(ctx, srv, calls) }()
	for range cap(stopped) {
		if err := <-stopped; err != nil {
			log.Fatal(err)
		}
	}
}

func newServer(s *service) (*grpc.Server, error) {
	srv, err := rpc.NewServer(callers)
	if err != nil {
		return nil, err
	}
	providerv1.RegisterProviderServiceServer(srv, s)
	return srv, nil
}

// serve runs until ctx ends, then lets open requests finish.
func serve(ctx context.Context, l net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// Docker kills the container ten seconds after it asks it to stop.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return err
	}
	if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

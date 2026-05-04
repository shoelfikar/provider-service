package main

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/shoelfikar/payment-shared/kit/devcert"
	"github.com/shoelfikar/payment-shared/kit/rpc"
)

// Every method lets its own caller in, up to its answer to an empty request, and
// refuses the other services.
func TestCallers(t *testing.T) {
	services := []string{"gateway-service", "webhook-service", "payment-service", "provider-service", "notification-service"}
	certs := t.TempDir()
	if err := devcert.Write(certs, services...); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TLS_DIR", filepath.Join(certs, "provider-service"))
	srv, err := newServer(&service{routes: memory(nil)})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	defer srv.Stop()

	for _, service := range services {
		t.Setenv("TLS_DIR", filepath.Join(certs, service))
		conn, err := rpc.Dial("passthrough:///provider-service:9090", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", l.Addr().String())
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for name, info := range srv.GetServiceInfo() {
			for _, m := range info.Methods {
				want := codes.PermissionDenied
				settings := strings.HasSuffix(m.Name, "Routes") || m.Name == "ListAuditLogs"
				if service == "gateway-service" && settings {
					want = map[string]codes.Code{"ListRoutes": codes.OK, "UpdateRoutes": codes.InvalidArgument, "ListAuditLogs": codes.OK}[m.Name]
				}
				if service == "payment-service" && !settings {
					want = map[string]codes.Code{"SelectProvider": codes.InvalidArgument, "CreateTransaction": codes.OK, "FindTransactions": codes.InvalidArgument, "FindRefunds": codes.FailedPrecondition, "CreateRefund": codes.OK}[m.Name]
				}
				err := conn.Invoke(t.Context(), "/"+name+"/"+m.Name, &emptypb.Empty{}, &emptypb.Empty{})
				if status.Code(err) != want {
					t.Errorf("%s calls %s: got %v, want %v", service, m.Name, err, want)
				}
			}
		}
	}
}

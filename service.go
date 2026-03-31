package main

import (
	"context"
	"log/slog"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/telemetry"

	"github.com/shoelfikar/provider-service/internal/xendit"
)

// service only knows QRIS at Xendit so far.
type service struct {
	providerv1.UnimplementedProviderServiceServer
	xendit *xendit.Client
}

func supported(p commonv1.Provider, m commonv1.Method) bool {
	return p == commonv1.Provider_PROVIDER_XENDIT && m == commonv1.Method_METHOD_QRIS
}

func (s *service) SelectProvider(_ context.Context, r *providerv1.SelectProviderRequest) (*providerv1.SelectProviderResponse, error) {
	p := commonv1.Provider_PROVIDER_XENDIT
	if !supported(p, r.GetMethod()) || slices.Contains(r.GetExclude(), p) {
		return nil, status.Errorf(codes.Unavailable, "no provider for %s", r.GetMethod())
	}
	return &providerv1.SelectProviderResponse{Provider: p}, nil
}

func (s *service) CreateTransaction(ctx context.Context, r *providerv1.CreateTransactionRequest) (*providerv1.CreateTransactionResponse, error) {
	ctx = telemetry.With(ctx, "reference_id", r.GetReferenceId())
	if !supported(r.GetProvider(), r.GetMethod()) {
		// An error would mean that the payment may exist.
		slog.ErrorContext(ctx, "asked for an unsupported payment", "provider", r.GetProvider(), "method", r.GetMethod())
		return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_NOT_SENT, ProviderCode: "UNSUPPORTED"}, nil
	}
	return s.xendit.CreateQRIS(ctx, r), nil
}

func (s *service) FindTransactions(ctx context.Context, r *providerv1.FindTransactionsRequest) (*providerv1.FindTransactionsResponse, error) {
	if !supported(r.GetProvider(), r.GetMethod()) {
		return nil, status.Errorf(codes.InvalidArgument, "cannot search for %s at %s", r.GetMethod(), r.GetProvider())
	}
	ctx = telemetry.With(ctx, "reference_id", r.GetReferenceId())
	found, err := s.xendit.Find(ctx, r.GetReferenceId())
	if err != nil {
		slog.WarnContext(ctx, "search failed", "err", err)
		// Not Unavailable: payment-service would then stop reading Kafka until the
		// provider is back.
		return nil, status.Error(codes.Aborted, err.Error())
	}
	return &providerv1.FindTransactionsResponse{Transactions: found}, nil
}

package main

import (
	"context"
	"log/slog"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/support"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

// adapter talks to one provider.
type adapter interface {
	Supports(commonv1.Method) bool
	Create(context.Context, *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse
	Find(ctx context.Context, m commonv1.Method, referenceID, transactionID string) ([]*providerv1.Transaction, error)
	FindRefunds(ctx context.Context, transactionID, referenceID string) (paymentID string, found []*providerv1.Refund, err error)
	Refund(context.Context, *providerv1.CreateRefundRequest) *providerv1.CreateRefundResponse
}

type service struct {
	providerv1.UnimplementedProviderServiceServer
	// adapters has only the providers with credentials.
	adapters adapters
	// routes is only for new attempts and new refunds. The others stay at their
	// provider, also if it is switched off.
	routes interface {
		list(context.Context, commonv1.Method) ([]*providerv1.Route, error)
		replace(ctx context.Context, adminID string, m commonv1.Method, all []*providerv1.Route) error
		auditLogs(ctx context.Context, after *string) (page []*providerv1.AuditLog, more bool, err error)
	}
}

// adapter returns nil if the provider cannot take the method.
func (s *service) adapter(p commonv1.Provider, m commonv1.Method) adapter {
	if a := s.adapters[p]; a != nil && a.Supports(m) {
		return a
	}
	return nil
}

// warnSkipped names the providers that are switched on, but that are never used.
func (s *service) warnSkipped(ctx context.Context) error {
	all, err := s.findRoutes(ctx, 0)
	for _, r := range all {
		if r.GetPayments() && !r.GetHasCredentials() {
			slog.WarnContext(ctx, "this provider is skipped, because it has no credentials for the method", "provider", r.GetProvider().String(), "method", r.GetMethod().String())
		}
	}
	return err
}

func (s *service) SelectProvider(ctx context.Context, r *providerv1.SelectProviderRequest) (*providerv1.SelectProviderResponse, error) {
	if r.GetMethod() == 0 {
		return nil, status.Error(codes.InvalidArgument, "the method is missing")
	}
	all, err := s.findRoutes(ctx, r.GetMethod())
	if err != nil {
		return nil, err
	}
	for _, route := range all {
		if route.GetPayments() && route.GetHasCredentials() && !slices.Contains(r.GetExclude(), route.GetProvider()) {
			return &providerv1.SelectProviderResponse{Provider: route.GetProvider()}, nil
		}
	}
	return nil, status.Errorf(codes.Unavailable, "no provider for %s", r.GetMethod())
}

func (s *service) CreateTransaction(ctx context.Context, r *providerv1.CreateTransactionRequest) (*providerv1.CreateTransactionResponse, error) {
	ctx = telemetry.With(ctx, "reference_id", r.GetReferenceId())
	a := s.adapter(r.GetProvider(), r.GetMethod())
	if a == nil {
		// An error would mean that the payment may exist.
		slog.ErrorContext(ctx, "asked for an unsupported payment", "provider", r.GetProvider(), "method", r.GetMethod())
		return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_NOT_SENT, ProviderCode: "UNSUPPORTED"}, nil
	}
	return a.Create(ctx, r), nil
}

func (s *service) FindTransactions(ctx context.Context, r *providerv1.FindTransactionsRequest) (*providerv1.FindTransactionsResponse, error) {
	a := s.adapter(r.GetProvider(), r.GetMethod())
	if a == nil {
		return nil, status.Errorf(codes.InvalidArgument, "cannot search for %s at %s", r.GetMethod(), r.GetProvider())
	}
	ctx = telemetry.With(ctx, "reference_id", r.GetReferenceId())
	found, err := a.Find(ctx, r.GetMethod(), r.GetReferenceId(), r.GetProviderTransactionId())
	if err != nil {
		slog.WarnContext(ctx, "search failed", "err", err)
		// Not Unavailable: payment-service would then stop reading Kafka until the
		// provider is back.
		return nil, status.Error(codes.Aborted, err.Error())
	}
	return &providerv1.FindTransactionsResponse{Transactions: found}, nil
}

// refundable is an error if the method has no refunds at the provider.
func refundable(p commonv1.Provider, m commonv1.Method) error {
	if !support.Refunds(p, m) {
		return status.Errorf(codes.FailedPrecondition, "%s has no refunds for %s", p, m)
	}
	return nil
}

func (s *service) FindRefunds(ctx context.Context, r *providerv1.FindRefundsRequest) (*providerv1.FindRefundsResponse, error) {
	if err := refundable(r.GetProvider(), r.GetMethod()); err != nil {
		return nil, err
	}
	a := s.adapter(r.GetProvider(), r.GetMethod())
	if a == nil {
		return nil, status.Errorf(codes.InvalidArgument, "cannot search for refunds at %s", r.GetProvider())
	}
	if r.GetProviderTransactionId() == "" || r.GetReferenceId() == "" {
		return nil, status.Error(codes.InvalidArgument, "the transaction is missing")
	}
	ctx = telemetry.With(ctx, "reference_id", r.GetReferenceId())
	all, err := s.findRoutes(ctx, r.GetMethod())
	if err != nil {
		return nil, err
	}
	on := slices.ContainsFunc(all, func(route *providerv1.Route) bool {
		return route.GetProvider() == r.GetProvider() && route.GetRefunds()
	})
	paymentID, found, err := a.FindRefunds(ctx, r.GetProviderTransactionId(), r.GetReferenceId())
	if err != nil {
		slog.WarnContext(ctx, "cannot read the refunds", "err", err)
		return nil, status.Error(codes.Aborted, err.Error()) // not Unavailable, see FindTransactions
	}
	return &providerv1.FindRefundsResponse{ProviderPaymentId: paymentID, Refunds: found, NewRefundsOff: !on}, nil
}

func (s *service) CreateRefund(ctx context.Context, r *providerv1.CreateRefundRequest) (*providerv1.CreateRefundResponse, error) {
	ctx = telemetry.With(ctx, "reference_id", r.GetReferenceId())
	a := s.adapter(r.GetProvider(), r.GetMethod())
	if err := refundable(r.GetProvider(), r.GetMethod()); err != nil || a == nil || r.GetProviderPaymentId() == "" || r.GetReferenceId() == "" || r.GetAmountIdr() <= 0 {
		// An error would mean that the refund may exist.
		slog.ErrorContext(ctx, "asked for an impossible refund", "provider", r.GetProvider(), "method", r.GetMethod())
		return &providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_NOT_SENT, ProviderCode: "UNSUPPORTED"}, nil
	}
	return a.Refund(ctx, r), nil
}

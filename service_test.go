package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/xendit"
)

const (
	xenditID = commonv1.Provider_PROVIDER_XENDIT
	qris     = commonv1.Method_METHOD_QRIS
)

func TestSelectProvider(t *testing.T) {
	s := &service{}
	for _, m := range []commonv1.Method{qris, commonv1.Method_METHOD_VA, commonv1.Method_METHOD_OVO} {
		got, err := s.SelectProvider(t.Context(), &providerv1.SelectProviderRequest{Method: m})
		if err != nil || got.GetProvider() != xenditID {
			t.Errorf("%s: got %v, %v", m, got, err)
		}
	}
	for _, r := range []*providerv1.SelectProviderRequest{
		{Method: qris, Exclude: []commonv1.Provider{xenditID}},
		{},
	} {
		if got, err := s.SelectProvider(t.Context(), r); status.Code(err) != codes.Unavailable {
			t.Errorf("%v: got %v, %v", r, got, err)
		}
	}
}

func TestProviderDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	s := &service{xendit: xendit.New(srv.URL, "test-key")}

	made, err := s.CreateTransaction(t.Context(), &providerv1.CreateTransactionRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1"})
	if err != nil || made.GetOutcome() != providerv1.Outcome_OUTCOME_AMBIGUOUS {
		t.Errorf("create: got %v, %v", made, err)
	}
	// payment-service waits without a limit on Unavailable, so it must be another code.
	found, err := s.FindTransactions(t.Context(), &providerv1.FindTransactionsRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1"})
	if status.Code(err) != codes.Aborted {
		t.Errorf("search: got %v, %v", found, err)
	}

	made, err = s.CreateTransaction(t.Context(), &providerv1.CreateTransactionRequest{Provider: commonv1.Provider_PROVIDER_DOKU, Method: qris})
	if err != nil || made.GetOutcome() != providerv1.Outcome_OUTCOME_NOT_SENT {
		t.Errorf("unsupported create: got %v, %v", made, err)
	}
}

func TestRefunds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	s := &service{xendit: xendit.New(srv.URL, "test-key")}
	find := &providerv1.FindRefundsRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1", ProviderTransactionId: "pr-1"}
	if _, err := s.FindRefunds(t.Context(), find); status.Code(err) != codes.Aborted {
		t.Errorf("provider down: got %v", err)
	}
	for _, m := range []commonv1.Method{commonv1.Method_METHOD_VA, commonv1.Method_METHOD_OVO} {
		find.Method = m
		if _, err := s.FindRefunds(t.Context(), find); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: got %v", m, err)
		}
	}
	for _, tt := range []struct {
		change func(*providerv1.CreateRefundRequest)
		want   providerv1.Outcome
	}{
		{func(*providerv1.CreateRefundRequest) {}, providerv1.Outcome_OUTCOME_AMBIGUOUS},
		{func(r *providerv1.CreateRefundRequest) { r.Method = commonv1.Method_METHOD_VA }, providerv1.Outcome_OUTCOME_NOT_SENT},
		{func(r *providerv1.CreateRefundRequest) { r.Provider = commonv1.Provider_PROVIDER_DOKU }, providerv1.Outcome_OUTCOME_NOT_SENT},
		{func(r *providerv1.CreateRefundRequest) { r.ProviderPaymentId = "" }, providerv1.Outcome_OUTCOME_NOT_SENT},
		{func(r *providerv1.CreateRefundRequest) { r.AmountIdr = 0 }, providerv1.Outcome_OUTCOME_NOT_SENT},
	} {
		r := &providerv1.CreateRefundRequest{Provider: xenditID, Method: qris, ProviderPaymentId: "py-1", ReferenceId: "r1", AmountIdr: 3000}
		tt.change(r)
		if got, err := s.CreateRefund(t.Context(), r); err != nil || got.GetOutcome() != tt.want {
			t.Errorf("%v: got %v, %v", r, got, err)
		}
	}
}

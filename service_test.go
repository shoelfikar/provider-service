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
	for _, m := range []commonv1.Method{qris, commonv1.Method_METHOD_VA} {
		got, err := s.SelectProvider(t.Context(), &providerv1.SelectProviderRequest{Method: m})
		if err != nil || got.GetProvider() != xenditID {
			t.Errorf("%s: got %v, %v", m, got, err)
		}
	}
	for _, r := range []*providerv1.SelectProviderRequest{
		{Method: qris, Exclude: []commonv1.Provider{xenditID}},
		{Method: commonv1.Method_METHOD_OVO},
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

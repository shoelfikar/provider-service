package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/midtrans"
	"github.com/shoelfikar/provider-service/internal/xendit"
)

const (
	xenditID   = commonv1.Provider_PROVIDER_XENDIT
	midtransID = commonv1.Provider_PROVIDER_MIDTRANS
	dokuID     = commonv1.Provider_PROVIDER_DOKU
	qris       = commonv1.Method_METHOD_QRIS
	va         = commonv1.Method_METHOD_VA
)

// fake is a provider that only takes one method.
type fake struct {
	adapter
	name   string
	method commonv1.Method
}

func (f fake) Supports(m commonv1.Method) bool { return m == f.method }

func (f fake) Create(context.Context, *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse {
	return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_REJECTED, ProviderCode: f.name}
}

func (f fake) Find(context.Context, commonv1.Method, string, string) ([]*providerv1.Transaction, error) {
	return []*providerv1.Transaction{{ProviderTransactionId: f.name}}, nil
}

// stored keeps the routes without a database.
type stored struct {
	all []*providerv1.Route
	err error
}

func memory(orders map[commonv1.Method][]commonv1.Provider) *stored {
	return &stored{all: initialRoutes(orders)}
}

func (s *stored) list(_ context.Context, m commonv1.Method) (found []*providerv1.Route, err error) {
	for _, r := range s.all {
		if m == 0 || r.GetMethod() == m {
			found = append(found, r)
		}
	}
	return found, s.err
}

func (s *stored) replace(_ context.Context, _ string, _ commonv1.Method, all []*providerv1.Route) error {
	s.all = all
	return s.err
}

func (s *stored) auditLogs(context.Context, *string) ([]*providerv1.AuditLog, bool, error) {
	return nil, false, s.err
}

func TestSelectProvider(t *testing.T) {
	// DOKU has no credentials.
	s := &service{adapters: map[commonv1.Provider]adapter{
		xenditID: xendit.New("", "test-key"), midtransID: fake{name: "midtrans", method: va},
	}}
	type list = []commonv1.Provider
	for _, tt := range []struct {
		order, exclude list
		method         commonv1.Method
		want           commonv1.Provider // 0 for none
	}{
		{list{xenditID}, nil, va, xenditID},
		{list{xenditID, midtransID}, nil, va, xenditID},
		{list{midtransID, xenditID}, nil, va, midtransID},
		{list{midtransID, xenditID}, list{midtransID}, va, xenditID},
		{list{midtransID, xenditID}, list{midtransID, xenditID}, va, 0},
		{list{dokuID, midtransID, xenditID}, nil, va, midtransID},
		{list{dokuID}, nil, va, 0},
		{list{midtransID, xenditID}, nil, qris, xenditID},
		{list{midtransID}, nil, qris, 0},
		{nil, nil, va, 0},
	} {
		s.routes = memory(map[commonv1.Method][]commonv1.Provider{tt.method: tt.order})
		got, err := s.SelectProvider(t.Context(), &providerv1.SelectProviderRequest{Method: tt.method, Exclude: tt.exclude})
		if got.GetProvider() != tt.want || (tt.want == 0) != (status.Code(err) == codes.Unavailable) {
			t.Errorf("%+v: got %v, %v", tt, got, err)
		}
	}
	if got, err := s.SelectProvider(t.Context(), &providerv1.SelectProviderRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("no method: got %v, %v", got, err)
	}
}

// A running payment stays at its provider when the order changes.
func TestProviderOutOfOrder(t *testing.T) {
	s := &service{
		adapters: map[commonv1.Provider]adapter{midtransID: fake{name: "midtrans", method: va}, dokuID: fake{name: "doku", method: va}},
		routes:   memory(map[commonv1.Method][]commonv1.Provider{va: {dokuID}}),
	}
	made, err := s.CreateTransaction(t.Context(), &providerv1.CreateTransactionRequest{Provider: midtransID, Method: va})
	if err != nil || made.GetProviderCode() != "midtrans" {
		t.Errorf("create: got %v, %v", made, err)
	}
	found, err := s.FindTransactions(t.Context(), &providerv1.FindTransactionsRequest{Provider: midtransID, Method: va})
	if err != nil || len(found.GetTransactions()) != 1 || found.GetTransactions()[0].GetProviderTransactionId() != "midtrans" {
		t.Errorf("search: got %v, %v", found, err)
	}
}

func TestProviderDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	s := &service{adapters: map[commonv1.Provider]adapter{xenditID: xendit.New(srv.URL, "test-key")}}

	made, err := s.CreateTransaction(t.Context(), &providerv1.CreateTransactionRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1"})
	if err != nil || made.GetOutcome() != providerv1.Outcome_OUTCOME_AMBIGUOUS {
		t.Errorf("create: got %v, %v", made, err)
	}
	// payment-service waits without a limit on Unavailable, so it must be another code.
	found, err := s.FindTransactions(t.Context(), &providerv1.FindTransactionsRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1"})
	if status.Code(err) != codes.Aborted {
		t.Errorf("search: got %v, %v", found, err)
	}

	made, err = s.CreateTransaction(t.Context(), &providerv1.CreateTransactionRequest{Provider: dokuID, Method: qris})
	if err != nil || made.GetOutcome() != providerv1.Outcome_OUTCOME_NOT_SENT {
		t.Errorf("unsupported create: got %v, %v", made, err)
	}
}

func TestRefunds(t *testing.T) {
	none := &service{}
	if _, err := none.FindRefunds(t.Context(), &providerv1.FindRefundsRequest{Provider: xenditID, Method: qris}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("no credentials: got %v", err)
	}
	if got, err := none.CreateRefund(t.Context(), &providerv1.CreateRefundRequest{Provider: xenditID, Method: qris, ProviderPaymentId: "py-1", ReferenceId: "r1", AmountIdr: 1}); err != nil || got.GetOutcome() != providerv1.Outcome_OUTCOME_NOT_SENT {
		t.Errorf("no credentials: got %v, %v", got, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	s := &service{adapters: map[commonv1.Provider]adapter{xenditID: xendit.New(srv.URL, "test-key")}}
	s.adapters[midtransID] = midtrans.New(srv.URL, "test-key", nil)
	s.routes = memory(nil)
	find := &providerv1.FindRefundsRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1", ProviderTransactionId: "pr-1"}
	if _, err := s.FindRefunds(t.Context(), find); status.Code(err) != codes.Aborted {
		t.Errorf("provider down: got %v", err)
	}
	s.adapters[dokuID] = fake{name: "doku", method: qris}
	for p, without := range map[commonv1.Provider][]commonv1.Method{xenditID: {va, commonv1.Method_METHOD_OVO}, midtransID: {va, commonv1.Method_METHOD_OVO}, dokuID: {va, commonv1.Method_METHOD_OVO, qris}} {
		for _, m := range without {
			find.Provider, find.Method = p, m
			if _, err := s.FindRefunds(t.Context(), find); status.Code(err) != codes.FailedPrecondition {
				t.Errorf("%s %s: got %v", p, m, err)
			}
		}
	}
	for _, tt := range []struct {
		change func(*providerv1.CreateRefundRequest)
		want   providerv1.Outcome
	}{
		{func(*providerv1.CreateRefundRequest) {}, providerv1.Outcome_OUTCOME_AMBIGUOUS},
		{func(r *providerv1.CreateRefundRequest) { r.Method = commonv1.Method_METHOD_VA }, providerv1.Outcome_OUTCOME_NOT_SENT},
		{func(r *providerv1.CreateRefundRequest) { r.Provider = midtransID }, providerv1.Outcome_OUTCOME_AMBIGUOUS},
		{func(r *providerv1.CreateRefundRequest) { r.Provider, r.Method = midtransID, commonv1.Method_METHOD_VA }, providerv1.Outcome_OUTCOME_NOT_SENT},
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

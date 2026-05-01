package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/xendit"
)

// short writes routes as "doku+r xendit+ midtrans!": a plus for payments, an r for
// refunds, and ! for missing credentials.
func short(all []*providerv1.Route) string {
	var out []string
	for _, r := range all {
		text := strings.ToLower(strings.TrimPrefix(r.GetProvider().String(), "PROVIDER_"))
		if r.GetPayments() {
			text += "+"
		}
		if r.GetRefunds() {
			text += "r"
		}
		if !r.GetHasCredentials() {
			text += "!"
		}
		out = append(out, text)
	}
	return strings.Join(out, " ")
}

func route(p commonv1.Provider, payments, refunds bool) *providerv1.Route {
	return &providerv1.Route{Provider: p, Payments: payments, Refunds: refunds}
}

func TestRoutes(t *testing.T) {
	pool := database(t)
	ctx := t.Context()
	const dana = commonv1.Method_METHOD_DANA
	// Midtrans has no credentials for DANA, and DOKU has none at all.
	s := &service{routes: routes{pool}, adapters: adapters{xenditID: xendit.New("", "test-key"), midtransID: fake{name: "midtrans", method: va}}}
	seed := func(t *testing.T, orders map[commonv1.Method][]commonv1.Provider) {
		t.Helper()
		if err := (routes{pool}).seed(ctx, initialRoutes(orders)); err != nil {
			t.Fatal(err)
		}
	}
	empty := func(t *testing.T) {
		t.Helper()
		if _, err := pool.Exec(ctx, `TRUNCATE method_routes`); err != nil {
			t.Fatal(err)
		}
	}
	of := func(t *testing.T, m commonv1.Method) string {
		t.Helper()
		all, err := s.findRoutes(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return short(all)
	}
	update := func(m commonv1.Method, all ...*providerv1.Route) (*providerv1.UpdateRoutesResponse, error) {
		return s.UpdateRoutes(ctx, &providerv1.UpdateRoutesRequest{Method: m, Routes: all, AdminId: "admin1"})
	}

	t.Run("the environment only fills an empty database", func(t *testing.T) {
		empty(t)
		seed(t, map[commonv1.Method][]commonv1.Provider{va: {midtransID, xenditID}, dana: {dokuID, xenditID}, qris: {xenditID}})
		for m, want := range map[commonv1.Method]string{va: "midtrans+ xendit+ doku!", dana: "doku+r! xendit+r midtrans!", qris: "xendit+r midtrans! doku!"} {
			if got := of(t, m); got != want {
				t.Errorf("%s: got %q, want %q", m, got, want)
			}
		}
		seed(t, map[commonv1.Method][]commonv1.Provider{va: {dokuID}, dana: {midtransID}, qris: {dokuID}})
		if got := of(t, va); got != "midtrans+ xendit+ doku!" {
			t.Errorf("after another start: got %q", got)
		}
		all, err := s.ListRoutes(ctx, nil)
		if err != nil || len(all.GetRoutes()) != 9 || all.GetRoutes()[0].GetMethod() != qris || all.GetRoutes()[8].GetMethod() != dana {
			t.Errorf("list: got %v, %v", all, err)
		}
	})

	t.Run("a change counts for the next attempt", func(t *testing.T) {
		empty(t)
		seed(t, map[commonv1.Method][]commonv1.Provider{va: {xenditID}, dana: {xenditID}})
		next := func() commonv1.Provider {
			got, _ := s.SelectProvider(ctx, &providerv1.SelectProviderRequest{Method: va})
			return got.GetProvider()
		}
		if next() != xenditID {
			t.Error("the first provider is not Xendit")
		}
		res, err := update(va, route(midtransID, true, false), route(dokuID, false, false), route(xenditID, true, false))
		if err != nil || short(res.GetRoutes()) != "midtrans+ doku! xendit+" || next() != midtransID {
			t.Errorf("another order: got %q, %v", short(res.GetRoutes()), err)
		}
		if _, err := update(va, route(midtransID, false, false), route(dokuID, false, false), route(xenditID, true, false)); err != nil || next() != xenditID {
			t.Errorf("switched off: %v", err)
		}
		if _, err := update(va, route(midtransID, false, false), route(dokuID, false, false), route(xenditID, false, false)); err != nil || next() != 0 {
			t.Errorf("all off: %v", err)
		}
		if got := of(t, dana); got != "xendit+r midtrans! doku!" {
			t.Errorf("another method changed: %q", got)
		}
		if _, err := update(dana, route(xenditID, true, false), route(midtransID, false, false), route(dokuID, false, false)); err != nil || of(t, dana) != "xendit+ midtrans! doku!" {
			t.Errorf("refunds off: got %q, %v", of(t, dana), err)
		}
	})

	t.Run("what cannot work is refused", func(t *testing.T) {
		empty(t)
		seed(t, map[commonv1.Method][]commonv1.Provider{va: {xenditID}, dana: {dokuID, xenditID}})
		x, m, d := route(xenditID, true, false), route(midtransID, false, false), route(dokuID, false, false)
		for name, tt := range map[string]struct {
			method commonv1.Method
			all    []*providerv1.Route
			want   codes.Code
			text   string
		}{
			"no method":                     {0, []*providerv1.Route{x, m, d}, codes.InvalidArgument, ""},
			"unknown method":                {99, []*providerv1.Route{x, m, d}, codes.InvalidArgument, ""},
			"no provider":                   {va, nil, codes.InvalidArgument, ""},
			"a provider is missing":         {va, []*providerv1.Route{x, m}, codes.InvalidArgument, ""},
			"a provider is there twice":     {va, []*providerv1.Route{x, m, m}, codes.InvalidArgument, ""},
			"an unknown provider":           {va, []*providerv1.Route{x, m, route(9, false, false)}, codes.InvalidArgument, ""},
			"payments without credentials":  {va, []*providerv1.Route{x, m, route(dokuID, true, false)}, codes.FailedPrecondition, "doku has no credentials"},
			"refunds without credentials":   {dana, []*providerv1.Route{x, route(midtransID, false, true), d}, codes.FailedPrecondition, "midtrans has no credentials"},
			"refunds of a virtual account":  {va, []*providerv1.Route{route(xenditID, true, true), m, d}, codes.FailedPrecondition, "xendit has no refunds"},
			"refunds without support first": {va, []*providerv1.Route{x, m, route(dokuID, false, true)}, codes.FailedPrecondition, "doku has no refunds"},
		} {
			if _, err := update(tt.method, tt.all...); status.Code(err) != tt.want || !strings.Contains(err.Error(), tt.text) {
				t.Errorf("%s: got %v", name, err)
			}
		}
		if _, err := s.UpdateRoutes(ctx, &providerv1.UpdateRoutesRequest{Method: va, Routes: []*providerv1.Route{x, m, d}}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("no admin: got %v", err)
		}
		if got := of(t, va) + ", " + of(t, dana); got != "xendit+ midtrans doku!, doku+r! xendit+r midtrans!" {
			t.Errorf("something changed: %q", got)
		}
		// It was on before, so it does not block the change of another provider.
		res, err := update(dana, route(xenditID, false, true), route(dokuID, true, true), m)
		if err != nil || short(res.GetRoutes()) != "xenditr doku+r! midtrans!" {
			t.Errorf("stays on: got %q, %v", short(res.GetRoutes()), err)
		}
	})

	t.Run("two admins at once leave one of both settings", func(t *testing.T) {
		empty(t)
		seed(t, map[commonv1.Method][]commonv1.Provider{va: {xenditID}})
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Go(func() {
				x, m, d := route(xenditID, true, false), route(midtransID, true, false), route(dokuID, false, false)
				all := []*providerv1.Route{x, m, d}
				if i%2 == 0 {
					x.Payments = false
					all = []*providerv1.Route{d, m, x}
				}
				if _, err := update(va, all...); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if got := of(t, va); got != "xendit+ midtrans+ doku!" && got != "doku! midtrans+ xendit" {
			t.Errorf("got a mix: %q", got)
		}
	})
}

func TestAuditRoutes(t *testing.T) {
	pool := database(t)
	ctx := t.Context()
	table := routes{pool}
	s := &service{routes: table, adapters: adapters{xenditID: xendit.New("", "test-key"), midtransID: fake{name: "midtrans", method: va}}}
	if err := table.seed(ctx, initialRoutes(map[commonv1.Method][]commonv1.Provider{va: {xenditID}, qris: {xenditID}})); err != nil {
		t.Fatal(err)
	}
	update := func(t *testing.T, admin string, all ...*providerv1.Route) {
		t.Helper()
		if _, err := s.UpdateRoutes(ctx, &providerv1.UpdateRoutesRequest{Method: va, Routes: all, AdminId: admin}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(t *testing.T, after string) *providerv1.ListAuditLogsResponse {
		t.Helper()
		res, err := s.ListAuditLogs(ctx, &providerv1.ListAuditLogsRequest{AfterId: after})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	x, m, d := route(xenditID, true, false), route(midtransID, true, false), route(dokuID, false, false)

	if got := page(t, ""); len(got.GetAuditLogs()) != 0 || got.GetMore() {
		t.Errorf("the first start is not a change: %v", got)
	}
	update(t, "admin1", m, x, d)
	update(t, "admin2", m, x, d) // nothing new
	// A refused change stores nothing.
	if _, err := s.UpdateRoutes(ctx, &providerv1.UpdateRoutesRequest{Method: va, AdminId: "admin2", Routes: []*providerv1.Route{x, m, route(dokuID, true, false)}}); err == nil {
		t.Error("DOKU has no credentials")
	}
	got := page(t, "").GetAuditLogs()
	if len(got) != 1 {
		t.Fatalf("got %d entries", len(got))
	}
	change := got[0].GetRoutes()
	if got[0].GetAdminId() != "admin1" || change.GetMethod() != va || time.Since(got[0].GetCreatedAt().AsTime()).Abs() > time.Minute ||
		short(change.GetOld()) != "xendit+! midtrans! doku!" || short(change.GetNew()) != "midtrans+! xendit+! doku!" {
		t.Errorf("got %v", got[0])
	}

	// Without the entry, there is no change either.
	if _, err := pool.Exec(ctx, `ALTER TABLE audit_logs RENAME TO gone`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateRoutes(ctx, &providerv1.UpdateRoutesRequest{Method: va, AdminId: "admin1", Routes: []*providerv1.Route{x, m, d}}); status.Code(err) != codes.Aborted {
		t.Errorf("no audit log: got %v", err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE gone RENAME TO audit_logs`); err != nil {
		t.Fatal(err)
	}
	if all, err := s.findRoutes(ctx, va); err != nil || short(all) != "midtrans+ xendit+ doku!" {
		t.Errorf("a change without an entry: %q, %v", short(all), err)
	}

	// Each entry starts where the one before it ended, also for changes at once.
	var wg sync.WaitGroup
	for i := range 2*auditPage + 10 {
		wg.Go(func() {
			all := []*providerv1.Route{x, m, d}
			if i%2 == 0 {
				all = []*providerv1.Route{d, m, x}
			}
			if _, err := s.UpdateRoutes(ctx, &providerv1.UpdateRoutesRequest{Method: va, Routes: all, AdminId: "admin1"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for i := range 2 * auditPage { // enough for three pages
		if i%2 == 0 {
			update(t, "admin1", x, m, d)
		} else {
			update(t, "admin1", d, m, x)
		}
	}
	var all []*providerv1.AuditLog
	for pages, after := 0, ""; ; pages++ {
		res := page(t, after)
		all = append(all, res.GetAuditLogs()...)
		if !res.GetMore() {
			if pages < 2 || len(res.GetAuditLogs()) == 0 {
				t.Errorf("got %d more pages, and the last has %d", pages, len(res.GetAuditLogs()))
			}
			break
		}
		if len(res.GetAuditLogs()) != auditPage {
			t.Fatalf("a page has %d entries", len(res.GetAuditLogs()))
		}
		after = all[len(all)-1].GetId()
	}
	for i := range len(all) - 1 {
		if got, want := short(all[i].GetRoutes().GetOld()), short(all[i+1].GetRoutes().GetNew()); got != want {
			t.Errorf("entry %d starts with %q, and the one before it ended with %q", i, got, want)
		}
	}
	if _, err := s.ListAuditLogs(ctx, &providerv1.ListAuditLogsRequest{AfterId: "x"}); status.Code(err) != codes.NotFound {
		t.Errorf("a wrong ID: got %v", err)
	}
}

func TestNewRefundsOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"reference_id":"ref1"}`)) }))
	defer srv.Close()
	rows := memory(map[commonv1.Method][]commonv1.Provider{qris: {dokuID}})
	s := &service{routes: rows, adapters: adapters{xenditID: xendit.New(srv.URL, "test-key")}}
	find := &providerv1.FindRefundsRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1", ProviderTransactionId: "pr-1"}
	for _, on := range []bool{false, true} {
		for _, r := range rows.all {
			if r.GetMethod() == qris {
				r.Refunds = (r.GetProvider() == xenditID) == on
			}
		}
		if got, err := s.FindRefunds(t.Context(), find); err != nil || got.GetNewRefundsOff() == on {
			t.Errorf("switch %v: got %v, %v", on, got, err)
		}
	}
}

// payment-service waits without a limit on Unavailable, so a broken database must
// give another code.
func TestRoutesWithoutDatabase(t *testing.T) {
	rows := memory(nil)
	rows.err = errors.New("no database")
	s := &service{routes: rows, adapters: adapters{xenditID: xendit.New("", "test-key")}}
	_, sel := s.SelectProvider(t.Context(), &providerv1.SelectProviderRequest{Method: qris})
	_, find := s.FindRefunds(t.Context(), &providerv1.FindRefundsRequest{Provider: xenditID, Method: qris, ReferenceId: "ref1", ProviderTransactionId: "pr-1"})
	_, list := s.ListRoutes(t.Context(), nil)
	_, update := s.UpdateRoutes(t.Context(), &providerv1.UpdateRoutesRequest{Method: qris, AdminId: "admin1"})
	_, logs := s.ListAuditLogs(t.Context(), nil)
	for i, err := range []error{sel, find, list, update, logs} {
		if status.Code(err) != codes.Aborted || strings.Contains(err.Error(), "no database") {
			t.Errorf("%d: got %v", i, err)
		}
	}
}

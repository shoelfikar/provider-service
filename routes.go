package main

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/support"
)

// routes keeps which provider takes which method. Every use reads the database,
// so a change counts at once in every instance.
type routes struct{ db *pgxpool.Pool }

var allProviders = []commonv1.Provider{commonv1.Provider_PROVIDER_XENDIT, commonv1.Provider_PROVIDER_MIDTRANS, commonv1.Provider_PROVIDER_DOKU}

// initialRoutes switches on what the orders of the environment have, and puts
// the other providers after them.
func initialRoutes(orders map[commonv1.Method][]commonv1.Provider) (all []*providerv1.Route) {
	for m, order := range orders {
		for _, p := range order {
			all = append(all, &providerv1.Route{Method: m, Provider: p, Payments: true, Refunds: support.Refunds(p, m)})
		}
		for _, p := range allProviders {
			if !slices.Contains(order, p) {
				all = append(all, &providerv1.Route{Method: m, Provider: p})
			}
		}
	}
	return all
}

const insertRoutes = `INSERT INTO method_routes (method, provider, position, payments, refunds)
	SELECT * FROM unnest($1::text[], $2::text[], $3::int[], $4::boolean[], $5::boolean[])`

func methodName(m commonv1.Method) string { return strings.TrimPrefix(m.String(), "METHOD_") }

// columns returns the arguments of insertRoutes. Every writer takes the rows in
// the same order, so that two of them never wait for each other.
func columns(all []*providerv1.Route) []any {
	type row struct {
		method, provider  string
		position          int
		payments, refunds bool
	}
	var rows []row
	for i, r := range all {
		rows = append(rows, row{methodName(r.GetMethod()), strings.TrimPrefix(r.GetProvider().String(), "PROVIDER_"), i, r.GetPayments(), r.GetRefunds()})
	}
	slices.SortFunc(rows, func(a, b row) int {
		return cmp.Or(cmp.Compare(a.method, b.method), cmp.Compare(a.provider, b.provider))
	})
	var methods, providers []string
	var positions []int
	var payments, refunds []bool
	for _, r := range rows {
		methods, providers, positions = append(methods, r.method), append(providers, r.provider), append(positions, r.position)
		payments, refunds = append(payments, r.payments), append(refunds, r.refunds)
	}
	return []any{methods, providers, positions, payments, refunds}
}

// seed stores the routes that the database does not have yet.
func (s routes) seed(ctx context.Context, all []*providerv1.Route) error {
	_, err := s.db.Exec(ctx, insertRoutes+` ON CONFLICT DO NOTHING`, columns(all)...)
	return err
}

// list returns the routes of one method, or of all with method 0.
func (s routes) list(ctx context.Context, m commonv1.Method) ([]*providerv1.Route, error) {
	return listRoutes(ctx, s.db, m)
}

func listRoutes(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, m commonv1.Method) ([]*providerv1.Route, error) {
	name := ""
	if m != 0 {
		name = methodName(m)
	}
	rows, err := db.Query(ctx, `SELECT method, provider, payments, refunds FROM method_routes WHERE $1 IN ('', method) ORDER BY position`, name)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*providerv1.Route, error) {
		var r providerv1.Route
		var method, provider string
		err := row.Scan(&method, &provider, &r.Payments, &r.Refunds)
		r.Method, r.Provider = commonv1.Method(commonv1.Method_value["METHOD_"+method]), commonv1.Provider(commonv1.Provider_value["PROVIDER_"+provider])
		return &r, err
	})
	slices.SortStableFunc(all, func(a, b *providerv1.Route) int { return cmp.Compare(a.GetMethod(), b.GetMethod()) })
	return all, err
}

// replace stores every route of one method, and who did it. An equal one changes
// nothing, so it is not in the audit log.
func (s routes) replace(ctx context.Context, adminID string, m commonv1.Method, all []*providerv1.Route) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// The next admin waits here, so the old values are what this one replaces.
		if _, err := tx.Exec(ctx, `SELECT FROM method_routes WHERE method = $1 ORDER BY provider FOR UPDATE`, methodName(m)); err != nil {
			return err
		}
		old, err := listRoutes(ctx, tx, m)
		if err != nil {
			return err
		}
		if slices.EqualFunc(old, all, func(a, b *providerv1.Route) bool { return proto.Equal(a, b) }) {
			return nil
		}
		if _, err := tx.Exec(ctx, insertRoutes+` ON CONFLICT (method, provider) DO UPDATE
			SET position = excluded.position, payments = excluded.payments, refunds = excluded.refunds`, columns(all)...); err != nil {
			return err
		}
		return audit(ctx, tx, &providerv1.AuditLog{AdminId: adminID, Change: &providerv1.AuditLog_Routes{Routes: &providerv1.RoutesChange{Method: m, Old: old, New: all}}})
	})
}

// findRoutes reads the routes and adds what the database does not know.
func (s *service) findRoutes(ctx context.Context, m commonv1.Method) ([]*providerv1.Route, error) {
	all, err := s.routes.list(ctx, m)
	if err != nil {
		slog.ErrorContext(ctx, "cannot read the provider settings", "err", err)
		// Not Unavailable, see FindTransactions.
		return nil, status.Error(codes.Aborted, "cannot read the provider settings")
	}
	for _, r := range all {
		r.HasCredentials = s.adapter(r.GetProvider(), r.GetMethod()) != nil
	}
	return all, nil
}

func (s *service) ListRoutes(ctx context.Context, _ *providerv1.ListRoutesRequest) (*providerv1.ListRoutesResponse, error) {
	all, err := s.findRoutes(ctx, 0)
	return &providerv1.ListRoutesResponse{Routes: all}, err
}

func (s *service) UpdateRoutes(ctx context.Context, r *providerv1.UpdateRoutesRequest) (*providerv1.UpdateRoutesResponse, error) {
	m := r.GetMethod()
	if commonv1.Method_name[int32(m)] == "" || m == 0 || r.GetAdminId() == "" {
		return nil, status.Error(codes.InvalidArgument, "the method or the admin is missing")
	}
	old, err := s.findRoutes(ctx, m)
	if err != nil {
		return nil, err
	}
	var all []*providerv1.Route
	for _, want := range r.GetRoutes() {
		p := want.GetProvider()
		if !slices.Contains(allProviders, p) || slices.ContainsFunc(all, func(r *providerv1.Route) bool { return r.GetProvider() == p }) {
			return nil, status.Error(codes.InvalidArgument, "every provider must be there once")
		}
		name := strings.ToLower(strings.TrimPrefix(p.String(), "PROVIDER_"))
		if want.GetRefunds() && !support.Refunds(p, m) {
			return nil, status.Errorf(codes.FailedPrecondition, "%s has no refunds for this method", name)
		}
		// What is on already may stay, so that the others can still change.
		i := slices.IndexFunc(old, func(r *providerv1.Route) bool { return r.GetProvider() == p })
		if s.adapter(p, m) == nil && (want.GetPayments() && (i < 0 || !old[i].GetPayments()) || want.GetRefunds() && (i < 0 || !old[i].GetRefunds())) {
			return nil, status.Errorf(codes.FailedPrecondition, "%s has no credentials for this method", name)
		}
		all = append(all, &providerv1.Route{Method: m, Provider: p, Payments: want.GetPayments(), Refunds: want.GetRefunds()})
	}
	if len(all) != len(allProviders) {
		return nil, status.Error(codes.InvalidArgument, "every provider must be there once")
	}
	if err := s.routes.replace(ctx, r.GetAdminId(), m, all); err != nil {
		slog.ErrorContext(ctx, "cannot store the provider settings", "err", err)
		return nil, status.Error(codes.Aborted, "cannot store the provider settings")
	}
	slog.InfoContext(ctx, "provider settings changed", "admin_id", r.GetAdminId(), "method", m.String())
	all, err = s.findRoutes(ctx, m)
	return &providerv1.UpdateRoutesResponse{Routes: all}, err
}

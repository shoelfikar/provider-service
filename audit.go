package main

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// auditPage is part of the description in provider.proto.
const auditPage = 50

// audit stores entry in the transaction of the change, so that there is never one
// without the other.
func audit(ctx context.Context, tx pgx.Tx, entry *providerv1.AuditLog) error {
	b, err := protojson.Marshal(entry)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO audit_logs (id, entry) VALUES ($1, $2)`, uuid.NewV7().String(), b)
	return err
}

// auditLogs returns a page of them, newest first, and whether there are more.
// after is the last ID of the page before, or nil.
func (s routes) auditLogs(ctx context.Context, after *string) (page []*providerv1.AuditLog, more bool, err error) {
	rows, _ := s.db.Query(ctx, `SELECT id, created_at, entry FROM audit_logs WHERE $1::uuid IS NULL OR id < $1 ORDER BY id DESC LIMIT $2`, after, auditPage+1)
	page, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*providerv1.AuditLog, error) {
		var id string
		var at time.Time
		var b []byte
		if err := row.Scan(&id, &at, &b); err != nil {
			return nil, err
		}
		entry := &providerv1.AuditLog{}
		// A newer version may have stored fields that this one does not know.
		err := protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(b, entry)
		entry.Id, entry.CreatedAt = id, timestamppb.New(at)
		return entry, err
	})
	if more = len(page) > auditPage; more {
		page = page[:auditPage]
	}
	return page, more, err
}

func (s *service) ListAuditLogs(ctx context.Context, r *providerv1.ListAuditLogsRequest) (*providerv1.ListAuditLogsResponse, error) {
	var after *string
	if id := r.GetAfterId(); id != "" {
		if _, err := uuid.Parse(id); err != nil {
			return nil, status.Error(codes.NotFound, "no such entry")
		}
		after = &id
	}
	page, more, err := s.routes.auditLogs(ctx, after)
	if err != nil {
		slog.ErrorContext(ctx, "cannot read the audit log", "err", err)
		// Not Unavailable, see FindTransactions.
		return nil, status.Error(codes.Aborted, "cannot read the audit log")
	}
	return &providerv1.ListAuditLogsResponse{AuditLogs: page, More: more}, nil
}

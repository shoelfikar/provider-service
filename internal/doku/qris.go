package doku

import (
	"context"
	"errors"
	"log/slog"
	"time"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/snap"
)

// QRIS is made from the docs and not tested, because we have no merchant ID.
// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/qris.md

// qris is the body of a create.
func (c *Client) qris(r *providerv1.CreateTransactionRequest, expires time.Time) map[string]any {
	return map[string]any{
		"partnerReferenceNo": r.GetReferenceId(),
		"amount":             snap.IDR(r.GetAmountIdr()),
		"merchantId":         c.merchantID,
		"terminalId":         c.terminalID,
		"validityPeriod":     snap.Format(expires), // 30 days without it
		// DOKU wants a postal code. The fee type 1 means no tips.
		"additionalInfo": map[string]any{"postalCode": "12190", "feeType": "1"},
	}
}

// findQRIS needs the ID that DOKU gave, and the status API that order uses does
// not list QRIS. With such an ID the payment exists, so not finding it is an
// error. The answer has no QR string.
func (c *Client) findQRIS(ctx context.Context, referenceID, transactionID string) (*providerv1.Transaction, error) {
	if transactionID == "" {
		return nil, errors.New("doku search: no ID of DOKU for this QRIS")
	}
	var p struct {
		ID          string     `json:"originalReferenceNo"`
		ReferenceID string     `json:"originalPartnerReferenceNo"`
		Status      string     `json:"latestTransactionStatus"`
		Amount      snap.Money `json:"amount"`
		Paid        string     `json:"paidTime"`
	}
	if err := c.ask(ctx, "/snap-adapter/b2b/v1.0/qr/qr-mpm-query", map[string]any{
		"originalReferenceNo": transactionID, "originalPartnerReferenceNo": referenceID, "serviceCode": "47", "merchantId": c.merchantID,
	}, &p); err != nil {
		return nil, err
	}
	if p.ID != transactionID || p.ReferenceID != referenceID {
		return nil, errors.New("doku search: the answer has another payment")
	}
	amount, err := rupiah(p.Amount)
	if err != nil {
		return nil, err
	}
	t := &providerv1.Transaction{ProviderTransactionId: transactionID, AmountIdr: amount}
	// The page of QRIS lists no codes, so these are from the status API of SNAP.
	// https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/snap.md
	switch p.Status {
	// A refund does not change that the customer has paid.
	case "00", "04":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
		t.PaidAt = c.snap.Time(ctx, p.Paid)
	case "01", "02", "03":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
	case "05", "06":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "unknown status from doku", "status", p.Status, "transaction_id", transactionID)
	}
	return t, nil
}

package doku

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/snap"
)

// debit is what SNAP knows about a payment by a wallet.
type debit struct {
	ID      string     `json:"originalExternalId"`
	Status  string     `json:"latestTransactionStatus"`
	Amount  snap.Money `json:"transAmount"`
	Paid    string     `json:"paidTime"`
	Refunds []struct {
		ID          string     `json:"refundNo"`
		ReferenceID string     `json:"partnerRefundNo"`
		Amount      snap.Money `json:"refundAmount"`
		Status      string     `json:"refundStatus"`
	} `json:"refundHistory"`
}

// debit returns an error if SNAP has another payment for the reference.
// https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/snap.md
func (c *Client) debit(ctx context.Context, transactionID, referenceID string) (*debit, error) {
	p := &debit{}
	if err := c.ask(ctx, "/orders/v1.0/debit/status", map[string]any{"originalPartnerReferenceNo": referenceID, "serviceCode": "55"}, p); err != nil {
		return nil, err
	}
	if p.ID != transactionID {
		return nil, errors.New("doku search: SNAP has another payment")
	}
	return p, nil
}

// FindRefunds reads every refund of a payment by a wallet. A new refund needs our
// reference of the payment, so that is the ID that it returns.
func (c *Client) FindRefunds(ctx context.Context, transactionID, referenceID string) (paymentID string, found []*providerv1.Refund, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.findTimeout)
	defer cancel()
	p, err := c.debit(ctx, transactionID, referenceID)
	if err != nil {
		return "", nil, err
	}
	switch p.Status {
	case "00":
	case "04": // also if only a part went back
		// An empty list would allow the same refund again.
		if len(p.Refunds) == 0 {
			return "", nil, errors.New("doku has refunds but does not list them")
		}
	default:
		return "", nil, fmt.Errorf("doku has the payment as %q, so it has no refunds", p.Status)
	}
	for _, r := range p.Refunds {
		amount, err := rupiah(r.Amount)
		if err != nil {
			return "", nil, err
		}
		out := &providerv1.Refund{ProviderRefundId: r.ID, ReferenceId: r.ReferenceID, AmountIdr: amount}
		switch r.Status {
		case "00":
			out.Status = providerv1.RefundStatus_REFUND_STATUS_SUCCEEDED
		// The sandbox never answered with these two. They are from the docs.
		case "03":
			out.Status = providerv1.RefundStatus_REFUND_STATUS_PENDING
		case "04":
			out.Status = providerv1.RefundStatus_REFUND_STATUS_FAILED
		default:
			slog.WarnContext(ctx, "unknown status of a refund from doku", "status", r.Status, "provider_refund_id", r.ID)
		}
		found = append(found, out)
	}
	return referenceID, found, nil
}

// Refund sends one refund and never repeats it. With another X-EXTERNAL-ID, DOKU
// can return the money again for the same reference, so the caller must store
// the key before (E84).
// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/e-wallet/shopeepay.md
func (c *Client) Refund(ctx context.Context, r *providerv1.CreateRefundRequest) *providerv1.CreateRefundResponse {
	// The caller waits as long as for one request, so the token shares the time.
	ctx, cancel := context.WithTimeout(ctx, c.createTimeout)
	defer cancel()
	token, reason, err := c.snap.Token(ctx)
	if err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, reason, err)
	}
	code, answer, sent, err := c.snap.Post(ctx, "/direct-debit/core/v1/debit/refund", token, r.GetProviderKey(), map[string]any{
		"originalPartnerReferenceNo": r.GetProviderPaymentId(),
		"partnerRefundNo":            r.GetReferenceId(),
		"refundAmount":               snap.IDR(r.GetAmountIdr()),
		"reason":                     "Refund",
		"additionalInfo":             map[string]any{"channel": channel(r.GetMethod())},
	})
	if err != nil && !sent {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	if err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}

	// For DANA, the answer has a reference of the payment that is not ours.
	var p struct {
		Code        string     `json:"responseCode"`
		ID          string     `json:"refundNo"`
		ReferenceID string     `json:"partnerRefundNo"`
		Amount      snap.Money `json:"refundAmount"`
		Info        struct {
			Status string `json:"latestTransactionStatus"` // only from ShopeePay
		} `json:"additionalInfo"`
	}
	parseErr := json.Unmarshal(answer, &p)
	reason = cmp.Or(p.Code, fmt.Sprintf("HTTP %d", code))
	switch {
	case parseErr == nil && code == http.StatusOK && strings.HasPrefix(p.Code, "200") && p.ReferenceID == r.GetReferenceId() && p.Amount == snap.IDR(r.GetAmountIdr()):
		made := &providerv1.Refund{ProviderRefundId: p.ID, ReferenceId: p.ReferenceID, AmountIdr: r.GetAmountIdr()}
		// This is the status of a payment, so 04 does not mean here what it means in
		// the list. ShopeePay accepts a refund that the customer cannot hold yet,
		// and sends the money later.
		switch p.Info.Status {
		case "", "00":
			made.Status = providerv1.RefundStatus_REFUND_STATUS_SUCCEEDED
			return &providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Refund: made}
		case "03":
			made.Status = providerv1.RefundStatus_REFUND_STATUS_PENDING
			return &providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Refund: made}
		}
	// DOKU has no such payment, or nobody paid it.
	case refused(code), code == http.StatusNotFound && p.Code == "4045801":
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_REJECTED, reason, nil)
	}
	// Such as 409 for a reference or a key that DOKU has already (E83).
	return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, parseErr)
}

func refundFailed(ctx context.Context, o providerv1.Outcome, code string, err error) *providerv1.CreateRefundResponse {
	slog.WarnContext(ctx, "doku made no refund that we know of", "outcome", o, "code", code, "err", err)
	return &providerv1.CreateRefundResponse{Outcome: o, ProviderCode: code}
}

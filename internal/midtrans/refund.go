package midtrans

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// refund has no status, because Midtrans only lists the refunds that it
// approved. The bank can take days to pay them out.
type refund struct {
	ID     json.Number `json:"refund_chargeback_id"`
	Key    string      `json:"refund_key"`
	Amount string      `json:"refund_amount"`
}

func (r refund) proto() (*providerv1.Refund, error) {
	amount, err := strconv.ParseInt(strings.TrimSuffix(r.Amount, ".00"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("refund amount: %w", err)
	}
	status := providerv1.RefundStatus_REFUND_STATUS_SUCCEEDED
	// A refund that the bank denied has the amount 0. The docs do not tell whether
	// the list has it too.
	if amount == 0 {
		status = providerv1.RefundStatus_REFUND_STATUS_FAILED
	}
	return &providerv1.Refund{ProviderRefundId: r.ID.String(), ReferenceId: r.Key, AmountIdr: amount, Status: status}, nil
}

// FindRefunds reads every refund of a payment. It also works for DANA, but only
// by the ID of the payment.
// https://docs.midtrans.com/reference/get-transaction-status
func (c *Client) FindRefunds(ctx context.Context, transactionID, referenceID string) (paymentID string, found []*providerv1.Refund, err error) {
	req, err := http.NewRequest(http.MethodGet, c.address+"/v2/"+url.PathEscape(transactionID)+"/status", nil)
	if err != nil {
		return "", nil, err
	}
	code, answer, _, err := c.send(ctx, c.findTimeout, "midtrans GET /v2/{id}/status", req)
	if err != nil {
		return "", nil, err
	}
	var p struct {
		payment
		Refunds []refund
	}
	if err := json.Unmarshal(answer, &p); err != nil {
		return "", nil, fmt.Errorf("midtrans refunds: HTTP %d: %w", code, err)
	}
	if code != http.StatusOK || p.Code != "200" {
		return "", nil, fmt.Errorf("midtrans refused to list the refunds: HTTP %d, code %q", code, p.Code)
	}
	if p.ID != transactionID || p.ReferenceID != referenceID {
		return "", nil, errors.New("midtrans answered with another payment")
	}
	switch p.Status {
	case "settlement":
	case "refund", "partial_refund":
		// An empty list would allow the same refund again.
		if len(p.Refunds) == 0 {
			return "", nil, errors.New("midtrans has refunds but does not list them")
		}
	default:
		return "", nil, fmt.Errorf("midtrans has the payment as %q, so it has no refunds", p.Status)
	}
	for _, r := range p.Refunds {
		out, err := r.proto()
		if err != nil {
			return "", nil, err
		}
		found = append(found, out)
	}
	return p.ID, found, nil
}

// Refund sends one refund and never repeats it. Our reference is the refund_key,
// so that the list has it.
// https://docs.midtrans.com/reference/refund-transaction
func (c *Client) Refund(ctx context.Context, r *providerv1.CreateRefundRequest) *providerv1.CreateRefundResponse {
	body, err := json.Marshal(map[string]any{"refund_key": r.GetReferenceId(), "amount": r.GetAmountIdr()})
	if err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	req, err := http.NewRequest(http.MethodPost, c.address+"/v2/"+url.PathEscape(r.GetProviderPaymentId())+"/refund", bytes.NewReader(body))
	if err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	req.Header.Set("Content-Type", "application/json")
	code, answer, sent, err := c.send(ctx, c.createTimeout, "midtrans POST /v2/{id}/refund", req)
	if err != nil && !sent {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	if err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}

	var p struct {
		refund
		Code string `json:"status_code"`
	}
	parseErr := json.Unmarshal(answer, &p)
	reason := cmp.Or(p.Code, fmt.Sprintf("HTTP %d", code))
	// Like for a create, most refusals come with HTTP 200.
	if code == http.StatusOK {
		code, _ = strconv.Atoi(p.Code)
	}
	if code == http.StatusUnauthorized {
		slog.ErrorContext(ctx, "midtrans refuses our key, so every refund fails until an admin fixes it")
	}
	made, err := p.proto()
	ours := err == nil && made.GetReferenceId() == r.GetReferenceId()
	switch {
	// After the second refund of a payment, this may be the sum of both. Then the
	// list tells.
	case code == http.StatusOK && ours && made.GetAmountIdr() == r.GetAmountIdr():
		return &providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Refund: made}
	// The bank denied it.
	case code == http.StatusAccepted && ours && made.GetStatus() == providerv1.RefundStatus_REFUND_STATUS_FAILED, refusedRefund(code) && p.Code == strconv.Itoa(code), refused(code):
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_REJECTED, reason, nil)
	}
	// Such as 406 for a refund_key that Midtrans has already.
	return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, cmp.Or(parseErr, err))
}

// refusedRefund has the refusals that only a refund gets. The sandbox answered
// with each of them: no such payment, a payment that is not paid or cannot be
// refunded, a wrong amount, and a refund that the bank does not take now.
func refusedRefund(code int) bool {
	switch code {
	case http.StatusNotFound, http.StatusPreconditionFailed, http.StatusRequestURITooLong, http.StatusTeapot:
		return true
	}
	return false
}

func refundFailed(ctx context.Context, o providerv1.Outcome, code string, err error) *providerv1.CreateRefundResponse {
	slog.WarnContext(ctx, "midtrans made no refund that we know of", "outcome", o, "code", code, "err", err)
	return &providerv1.CreateRefundResponse{Outcome: o, ProviderCode: code}
}

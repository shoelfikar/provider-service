package xendit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// Refundable is false for a virtual account, which Xendit refuses, and for OVO,
// where only merchant-initiated payments have refunds.
// https://docs.xendit.co/docs/ovo
func Refundable(m commonv1.Method) bool {
	return m == commonv1.Method_METHOD_QRIS || m == commonv1.Method_METHOD_DANA || m == commonv1.Method_METHOD_SHOPEEPAY
}

type refund struct {
	ID          string `json:"refund_id"`
	ReferenceID string `json:"reference_id"`
	PaymentID   string `json:"payment_id"`
	Amount      int64
	Status      string
}

// FindRefunds reads every refund of a payment request, and the ID of the payment
// that they belong to. That ID can be missing for a moment after the payment,
// and then paymentID is empty.
func (c *Client) FindRefunds(ctx context.Context, requestID, referenceID string) (paymentID string, found []*providerv1.Refund, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.findTimeout) // for both requests
	defer cancel()
	var p struct {
		ReferenceID string `json:"reference_id"`
		PaymentID   string `json:"latest_payment_id"`
	}
	code, answer, _, err := c.send(ctx, c.findTimeout, http.MethodGet, "/v3/payment_requests/"+url.PathEscape(requestID), nil)
	if err != nil {
		return "", nil, err
	}
	if code != http.StatusOK {
		return "", nil, fmt.Errorf("xendit refused a search: %s", errorCode(code, answer))
	}
	if err := json.Unmarshal(answer, &p); err != nil {
		return "", nil, err
	}
	if p.ReferenceID != referenceID {
		return "", nil, errors.New("xendit answered with another payment")
	}
	if p.PaymentID == "" {
		return "", nil, nil
	}
	code, answer, _, err = c.send(ctx, c.findTimeout, http.MethodGet, "/v3/refunds?payment_id="+url.QueryEscape(p.PaymentID), nil)
	if err != nil {
		return "", nil, err
	}
	// A wallet payment without refunds has no empty list. An unknown payment gets
	// the same error code, and only the message tells them apart.
	var missing struct {
		Message string `json:"message"`
	}
	if code == http.StatusNotFound && json.Unmarshal(answer, &missing) == nil && strings.HasPrefix(missing.Message, "Refunds not found") {
		return p.PaymentID, nil, nil
	}
	if code != http.StatusOK {
		return "", nil, fmt.Errorf("xendit refused to list the refunds: %s", errorCode(code, answer))
	}
	var list []refund
	if err := json.Unmarshal(answer, &list); err != nil {
		return "", nil, err
	}
	if list == nil {
		return "", nil, errors.New("xendit sent no list of refunds")
	}
	for _, r := range list {
		// Without this, a filter that Xendit ignores would give us other refunds.
		if r.PaymentID != p.PaymentID || r.ID == "" {
			return "", nil, errors.New("the list has the refund of another payment")
		}
		found = append(found, r.proto(ctx))
	}
	return p.PaymentID, found, nil
}

// Refund sends one refund and never repeats it. Xendit returns the money again
// for the same reference, also with the same Idempotency-Key.
// https://docs.xendit.co/apidocs/create-refund
func (c *Client) Refund(ctx context.Context, r *providerv1.CreateRefundRequest) *providerv1.CreateRefundResponse {
	body, err := json.Marshal(map[string]any{
		"reference_id": r.GetReferenceId(),
		"payment_id":   r.GetProviderPaymentId(),
		"amount":       r.GetAmountIdr(),
		"reason":       "REQUESTED_BY_CUSTOMER", // the only one that we tested
	})
	if err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	code, answer, sent, err := c.send(ctx, c.createTimeout, http.MethodPost, "/v3/refunds", body)
	if err != nil && !sent {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	if err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}
	if code == http.StatusUnauthorized {
		slog.ErrorContext(ctx, "xendit refuses our key, so every refund fails until an admin fixes it")
	}
	switch code {
	case http.StatusOK, http.StatusCreated:
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		o, reason := providerv1.Outcome_OUTCOME_REJECTED, errorCode(code, answer)
		// Xendit answers a second request with one of these while the first one
		// runs, so they do not prove that there is no refund.
		if reason == "REFUND_IN_PROGRESS" || reason == "INELIGIBLE_TRANSACTION" {
			o = providerv1.Outcome_OUTCOME_AMBIGUOUS
		}
		return refundFailed(ctx, o, reason, nil)
	default:
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, errorCode(code, answer), nil)
	}
	var made refund
	if err := json.Unmarshal(answer, &made); err != nil {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}
	out := made.proto(ctx)
	if made.ID == "" || made.ReferenceID != r.GetReferenceId() || made.Amount != r.GetAmountIdr() || out.GetStatus() == providerv1.RefundStatus_REFUND_STATUS_UNSPECIFIED {
		return refundFailed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", errors.New("the answer is not about our refund"))
	}
	return &providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Refund: out}
}

func (r refund) proto(ctx context.Context) *providerv1.Refund {
	out := &providerv1.Refund{ProviderRefundId: r.ID, ReferenceId: r.ReferenceID, AmountIdr: r.Amount}
	switch r.Status {
	case "PENDING":
		out.Status = providerv1.RefundStatus_REFUND_STATUS_PENDING
	case "SUCCEEDED":
		out.Status = providerv1.RefundStatus_REFUND_STATUS_SUCCEEDED
	case "FAILED":
		out.Status = providerv1.RefundStatus_REFUND_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "unknown refund status from xendit", "status", r.Status, "refund_id", r.ID)
	}
	return out
}

func refundFailed(ctx context.Context, o providerv1.Outcome, code string, err error) *providerv1.CreateRefundResponse {
	slog.WarnContext(ctx, "xendit made no refund that we know of", "outcome", o, "code", code, "err", err)
	return &providerv1.CreateRefundResponse{Outcome: o, ProviderCode: code}
}

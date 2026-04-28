package doku

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/wire"
)

// ovoPayment is what OVO told DOKU. Without an answer from OVO, DOKU calls the
// payment failed, although the customer may have paid.
type ovoPayment struct {
	Status, Date string
	Code         string `json:"response_code"`
}

// ovoRefusals are the codes that say that the customer did not pay. Only 14, an
// unknown number, and 61, too much money, are tested.
// https://docs.doku.com/developers/accept-payments/direct-api/non-snap/e-wallet/ovo-push-payment.md
var ovoRefusals = []string{"13", "14", "17", "56", "58", "61", "63", "64", "65", "67"}

// fill sets the status of t, and leaves it unspecified if the money may still
// have moved (E28).
func (p ovoPayment) fill(ctx context.Context, t *providerv1.Transaction) {
	switch {
	case p.Status == "SUCCESS" && p.Code == "00":
		t.Status, t.PaidAt = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID, date(ctx, p.Date)
	case p.Status == "FAILED" && slices.Contains(ovoRefusals, p.Code):
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "doku does not know whether the customer paid by ovo", "status", p.Status, "code", p.Code)
	}
}

// createOVO returns after the customer did something in the app of OVO, or
// after 70 seconds. This API has no token and no signed headers. A payment has
// no ID that is its own: the trace number of OVO is short, and 0 or missing if
// nobody paid. DOKU makes one payment for a reference, so that is the ID.
// https://docs.doku.com/developers/accept-payments/direct-api/non-snap/e-wallet/ovo-push-payment.md
func (c *Client) createOVO(ctx context.Context, r *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse {
	// DOKU wants 08, and calls a number with 62 unknown.
	phone := "0" + strings.TrimPrefix(r.GetCustomerPhone(), "+62")
	sum := sha256.Sum256(fmt.Appendf(nil, "%d%s%s%s%s", r.GetAmountIdr(), c.clientID, r.GetReferenceId(), phone, c.secret))
	body, err := json.Marshal(map[string]any{
		"client":   map[string]any{"id": c.clientID},
		"order":    map[string]any{"invoice_number": r.GetReferenceId(), "amount": r.GetAmountIdr()},
		"ovo_info": map[string]any{"ovo_id": phone},
		"security": map[string]any{"check_sum": hex.EncodeToString(sum[:])},
	})
	if err != nil {
		return lost(ctx, false, err)
	}
	const path = "/ovo-emoney/v1/payment"
	req, err := http.NewRequest(http.MethodPost, c.address+path, bytes.NewReader(body))
	if err != nil {
		return lost(ctx, false, err)
	}
	req.Header.Set("Content-Type", "application/json")
	code, answer, sent, err := wire.Send(ctx, c.ovoTimeout, "doku POST "+path, req)
	if err != nil {
		return lost(ctx, sent, err)
	}
	var p struct {
		Order struct {
			ReferenceID string `json:"invoice_number"`
			Amount      float64
		}
		OVO ovoPayment `json:"ovo_payment"`
	}
	parseErr := json.Unmarshal(answer, &p)
	t := &providerv1.Transaction{ProviderTransactionId: r.GetReferenceId(), AmountIdr: r.GetAmountIdr()}
	if code == http.StatusOK && parseErr == nil && p.Order.ReferenceID == r.GetReferenceId() && p.Order.Amount == float64(r.GetAmountIdr()) {
		p.OVO.fill(ctx, t)
	}
	reason := cmp.Or(p.OVO.Code, p.OVO.Status, fmt.Sprintf("HTTP %d", code))
	switch {
	case t.Status != providerv1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED:
		return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, ProviderCode: reason, Transaction: t}
	case refused(code):
		return failed(ctx, providerv1.Outcome_OUTCOME_REJECTED, reason, nil)
	}
	return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, parseErr)
}

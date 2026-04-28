package midtrans

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/snap"
)

// DANAAddress only serves the sandbox. Live payments have another host.
const DANAAddress = "https://merchants.sbx.midtrans.com"

// DANA is only in BI-SNAP, the API standard of Bank Indonesia. That has its own
// address, credentials and form of answers.
type DANA struct{ api *snap.Client }

// NewDANA takes our private key as PKCS #8 in base64.
func NewDANA(address, clientID, secret, partnerID, key string) (*DANA, error) {
	rsaKey, err := snap.ParseKey("midtrans", key)
	if err != nil {
		return nil, err
	}
	return &DANA{&snap.Client{
		Provider: "midtrans", Address: address, TokenPath: "/v1.0/access-token/b2b", ClientID: clientID, Secret: secret,
		PartnerID: partnerID, ChannelID: "12345", Key: rsaKey, // any five digits are a channel
	}}, nil
}

// createDANA sends one create and never repeats it.
// https://docs.midtrans.com/reference/direct-debit-api-gopay
func (c *Client) createDANA(ctx context.Context, r *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse {
	// The caller waits as long as for one request, so the token shares the time.
	ctx, cancel := context.WithTimeout(ctx, c.createTimeout)
	defer cancel()
	token, reason, err := c.dana.api.Token(ctx)
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, reason, err)
	}
	expires := r.GetExpiresAt().AsTime()
	// Midtrans takes one day at most. The minute is for a clock that differs.
	if latest := time.Now().Add(24*time.Hour - time.Minute); expires.After(latest) {
		expires = latest
	}
	code, answer, sent, err := c.dana.api.Post(ctx, "/v1.0/debit/payment-host-to-host", token, r.GetReferenceId(), map[string]any{
		"partnerReferenceNo": r.GetReferenceId(),
		"chargeToken":        token,
		"merchantId":         c.dana.api.PartnerID,
		"validUpTo":          snap.Format(expires),
		"urlParams":          []any{map[string]any{"url": r.GetReturnUrl(), "type": "PAY_RETURN", "isDeeplink": "N"}},
		"payOptionDetails": []any{map[string]any{
			"payMethod":   "DANA",
			"payOption":   "DANA",
			"transAmount": snap.IDR(r.GetAmountIdr()),
		}},
	})
	if err != nil && !sent {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}

	var p struct {
		Code        string `json:"responseCode"`
		ID          string `json:"referenceNo"`
		ReferenceID string `json:"partnerReferenceNo"` // optional
		URL         string `json:"webRedirectUrl"`
	}
	parseErr := json.Unmarshal(answer, &p)
	reason = cmp.Or(p.Code, fmt.Sprintf("HTTP %d", code))
	// The code starts with the HTTP status.
	if code == http.StatusOK && len(p.Code) == 7 {
		code, _ = strconv.Atoi(p.Code[:3])
	}
	switch {
	case parseErr == nil && code == http.StatusOK && p.Code != "":
	case refused(code):
		return failed(ctx, providerv1.Outcome_OUTCOME_REJECTED, reason, nil)
	default:
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, parseErr)
	}
	instruction := link(ctx, p.URL)
	// A search can still find what is missing here.
	if p.ID == "" || instruction == nil || cmp.Or(p.ReferenceID, r.GetReferenceId()) != r.GetReferenceId() {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, errors.New("the answer is incomplete"))
	}
	return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Transaction: &providerv1.Transaction{
		ProviderTransactionId: p.ID, Status: providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING,
		// The amount and the time are optional in the answer, so these are ours.
		AmountIdr: r.GetAmountIdr(), ExpiresAt: timestamppb.New(expires), Instruction: instruction,
	}}
}

// findDANA searches by the X-EXTERNAL-ID of the create, which is our reference.
// The sandbox answers a search by an unknown ID of Midtrans with an error 500.
// https://docs.midtrans.com/reference/get-transaction-status-api
func (c *Client) findDANA(ctx context.Context, referenceID string) ([]*providerv1.Transaction, error) {
	if c.dana == nil {
		return nil, errors.New("midtrans search: no credentials for DANA")
	}
	ctx, cancel := context.WithTimeout(ctx, c.findTimeout)
	defer cancel()
	token, _, err := c.dana.api.Token(ctx)
	if err != nil {
		return nil, err
	}
	code, answer, _, err := c.dana.api.Post(ctx, "/v1.0/debit/status", token, rand.Text(), map[string]any{"originalExternalId": referenceID, "serviceCode": "54"})
	if err != nil {
		return nil, err
	}
	var p struct {
		Code        string     `json:"responseCode"`
		ID          string     `json:"originalReferenceNo"`
		ReferenceID string     `json:"originalPartnerReferenceNo"` // optional
		Status      string     `json:"latestTransactionStatus"`
		Amount      snap.Money `json:"transAmount"`
		Paid        string     `json:"paidTime"`
		Info        struct {
			Expires string `json:"validUpTo"`
		} `json:"additionalInfo"`
	}
	if err := json.Unmarshal(answer, &p); err != nil {
		return nil, fmt.Errorf("midtrans search: HTTP %d: %w", code, err)
	}
	if code == http.StatusNotFound && p.Code == "4045501" {
		return nil, nil
	}
	if code != http.StatusOK || !strings.HasPrefix(p.Code, "200") {
		return nil, fmt.Errorf("midtrans refused a search: HTTP %d, code %q", code, p.Code)
	}
	if p.Status == "07" {
		return nil, nil
	}
	if p.ID == "" || cmp.Or(p.ReferenceID, referenceID) != referenceID {
		return nil, errors.New("midtrans search: the answer has another payment")
	}
	amount, err := strconv.ParseInt(strings.TrimSuffix(p.Amount.Value, ".00"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("midtrans search: amount: %w", err)
	}
	t := &providerv1.Transaction{ProviderTransactionId: p.ID, AmountIdr: amount, ExpiresAt: c.dana.api.Time(ctx, p.Info.Expires)}
	switch p.Status {
	case "03":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
	// A refund does not change that the customer has paid.
	case "00", "04":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
		t.PaidAt = c.dana.api.Time(ctx, p.Paid)
	case "08":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
	case "05", "06", "09":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "unknown status from midtrans", "status", p.Status, "transaction_id", p.ID)
	}
	return []*providerv1.Transaction{t}, nil
}

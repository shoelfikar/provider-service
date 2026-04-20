// Package midtrans makes and finds payments at Midtrans, by QRIS, a virtual
// account at BCA, OVO, DANA or ShopeePay.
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
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/wire"
)

// Address only serves the sandbox. Live payments have another host.
const Address = "https://api.sandbox.midtrans.com"

// jakarta is the time zone of every time in an answer.
var jakarta = time.FixedZone("WIB", 7*60*60)

type Client struct {
	address, key               string
	createTimeout, findTimeout time.Duration
	// dana is nil without its credentials.
	dana *DANA
}

func New(address, key string, dana *DANA) *Client {
	return &Client{address: address, key: key, createTimeout: 20 * time.Second, findTimeout: 5 * time.Second, dana: dana}
}

func (c *Client) Supports(m commonv1.Method) bool {
	switch m {
	case commonv1.Method_METHOD_QRIS, commonv1.Method_METHOD_VA, commonv1.Method_METHOD_OVO, commonv1.Method_METHOD_SHOPEEPAY:
		return true
	case commonv1.Method_METHOD_DANA:
		return c.dana != nil
	}
	return false
}

// payment is the answer to a create and to a search. Everything is a string,
// also the amount and the code.
type payment struct {
	Code        string `json:"status_code"`
	ID          string `json:"transaction_id"`
	ReferenceID string `json:"order_id"`
	Amount      string `json:"gross_amount"`
	Status      string `json:"transaction_status"`
	Expires     string `json:"expiry_time"`
	Settled     string `json:"settlement_time"`
	// Only the answer to a create has it.
	QRString  string `json:"qr_string"`
	VANumbers []struct {
		Bank   string
		Number string `json:"va_number"`
	} `json:"va_numbers"`
	Actions []struct{ Name, URL string }
}

// Create sends one create and never repeats it.
// https://docs.midtrans.com/reference/charge-transactions-1
func (c *Client) Create(ctx context.Context, r *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse {
	if r.GetMethod() == commonv1.Method_METHOD_DANA {
		return c.createDANA(ctx, r)
	}
	in := map[string]any{
		"payment_type":        "qris",
		"transaction_details": map[string]any{"order_id": r.GetReferenceId(), "gross_amount": r.GetAmountIdr()},
		// It counts from the moment that Midtrans makes the payment.
		"custom_expiry": map[string]any{"expiry_duration": int64(time.Until(r.GetExpiresAt().AsTime()).Seconds()), "unit": "second"},
	}
	switch r.GetMethod() {
	case commonv1.Method_METHOD_VA:
		in["payment_type"], in["bank_transfer"] = "bank_transfer", map[string]any{"bank": "bca"}
	case commonv1.Method_METHOD_SHOPEEPAY:
		in["payment_type"], in["shopeepay"] = "shopeepay", map[string]any{"callback_url": r.GetReturnUrl()}
	case commonv1.Method_METHOD_OVO:
		// The docs write the number without the country.
		phone := "0" + strings.TrimPrefix(r.GetCustomerPhone(), "+62")
		in["payment_type"], in["ovo"] = "ovo", map[string]any{"payer_phone_number": phone}
		// Always 65 seconds. https://docs.midtrans.com/reference/ewallet-ovo
		delete(in, "custom_expiry")
	}
	body, err := json.Marshal(in)
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	req, err := http.NewRequest(http.MethodPost, c.address+"/v2/charge", bytes.NewReader(body))
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", r.GetProviderKey())
	code, answer, sent, err := c.send(ctx, c.createTimeout, "midtrans POST /v2/charge", req)
	if err != nil && !sent {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}

	var p payment
	parseErr := json.Unmarshal(answer, &p)
	reason := cmp.Or(p.Code, fmt.Sprintf("HTTP %d", code))
	// Most refusals come with HTTP 200, and only the body has the real code.
	if code == http.StatusOK {
		code, _ = strconv.Atoi(p.Code)
	}
	if code == http.StatusUnauthorized {
		slog.ErrorContext(ctx, "midtrans refuses our key, so every payment fails until an admin fixes it")
	}
	switch {
	case code == http.StatusOK, code == http.StatusCreated:
	// The number has no OVO account.
	case refused(code), code == http.StatusNotFound && p.Code == "404" && r.GetMethod() == commonv1.Method_METHOD_OVO:
		return failed(ctx, providerv1.Outcome_OUTCOME_REJECTED, reason, nil)
	default:
		// Such as 202 for a key that is still in use, and 406 for a reference
		// that already has a payment.
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, parseErr)
	}
	t, err := p.transaction(ctx, r.GetReferenceId())
	// OVO asks the customer on the phone, so our page needs nothing.
	missing := t.GetInstruction() == nil && r.GetMethod() != commonv1.Method_METHOD_OVO
	// A search can still find what is missing here.
	if err != nil || t.Status == providerv1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED ||
		t.Status == providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING && missing {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, cmp.Or(err, errors.New("the answer is incomplete")))
	}
	return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Transaction: t}
}

// Find returns an empty list only if Midtrans says that it has nothing. A
// reference can have several payments, but a search by it only gives the last
// one, so the payment of a webhook also needs a search by its own ID (E37). A
// payment by QRIS comes without its code (E35), and one by a wallet without its
// link.
func (c *Client) Find(ctx context.Context, m commonv1.Method, referenceID, transactionID string) ([]*providerv1.Transaction, error) {
	if m == commonv1.Method_METHOD_DANA {
		return c.findDANA(ctx, referenceID)
	}
	var found []*providerv1.Transaction
	t, err := c.status(ctx, referenceID, referenceID)
	if err != nil {
		return nil, err
	}
	if t != nil {
		found = append(found, t)
	}
	if transactionID == "" || t.GetProviderTransactionId() == transactionID {
		return found, nil
	}
	if t, err = c.status(ctx, transactionID, referenceID); err != nil {
		return nil, err
	}
	if t != nil {
		found = append(found, t)
	}
	return found, nil
}

// status takes the ID of a payment or its reference. It returns nil if Midtrans
// has no such payment.
// https://docs.midtrans.com/reference/get-transaction-status
func (c *Client) status(ctx context.Context, id, referenceID string) (*providerv1.Transaction, error) {
	req, err := http.NewRequest(http.MethodGet, c.address+"/v2/"+url.PathEscape(id)+"/status", nil)
	if err != nil {
		return nil, err
	}
	code, answer, _, err := c.send(ctx, c.findTimeout, "midtrans GET /v2/{id}/status", req)
	if err != nil {
		return nil, err
	}
	var p payment
	if err := json.Unmarshal(answer, &p); err != nil {
		return nil, fmt.Errorf("midtrans search: HTTP %d: %w", code, err)
	}
	// The sandbox sends this with HTTP 200.
	if p.Code == "404" && (code == http.StatusOK || code == http.StatusNotFound) {
		return nil, nil
	}
	if code != http.StatusOK || p.ID == "" {
		return nil, fmt.Errorf("midtrans refused a search: HTTP %d, code %q", code, p.Code)
	}
	t, err := p.transaction(ctx, referenceID)
	if err != nil {
		return nil, fmt.Errorf("midtrans search: %w", err)
	}
	return t, nil
}

// FindRefunds and Refund are never called, because support.Refunds does not
// have Midtrans yet.
func (*Client) FindRefunds(context.Context, string, string) (string, []*providerv1.Refund, error) {
	return "", nil, errors.New("refunds at midtrans are not supported")
}

func (*Client) Refund(context.Context, *providerv1.CreateRefundRequest) *providerv1.CreateRefundResponse {
	return &providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_NOT_SENT, ProviderCode: "UNSUPPORTED"}
}

func (c *Client) send(ctx context.Context, timeout time.Duration, name string, req *http.Request) (int, []byte, bool, error) {
	req.SetBasicAuth(c.key, "")
	req.Header.Set("Accept", "application/json")
	return wire.Send(ctx, timeout, name, req)
}

func (p *payment) transaction(ctx context.Context, referenceID string) (*providerv1.Transaction, error) {
	if p.ID == "" || p.ReferenceID != referenceID {
		return nil, errors.New("the answer has another payment")
	}
	amount, err := strconv.ParseInt(strings.TrimSuffix(p.Amount, ".00"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("amount: %w", err)
	}
	t := &providerv1.Transaction{ProviderTransactionId: p.ID, AmountIdr: amount, ExpiresAt: parseTime(ctx, p.Expires)}
	switch p.Status {
	case "pending":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
	// A refund does not change that the customer has paid.
	case "settlement", "capture", "refund", "partial_refund":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
		t.PaidAt = parseTime(ctx, p.Settled)
	case "expire":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
	case "deny", "cancel", "failure":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "unknown status from midtrans", "status", p.Status, "transaction_id", p.ID)
	}
	switch {
	case p.QRString != "":
		t.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_QrString{QrString: p.QRString}}
	case len(p.VANumbers) == 1 && p.VANumbers[0].Number != "":
		t.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_VirtualAccount{VirtualAccount: &commonv1.VirtualAccount{
			Bank: strings.ToUpper(p.VANumbers[0].Bank), Number: p.VANumbers[0].Number,
		}}}
	}
	for _, a := range p.Actions {
		if a.Name == "deeplink-redirect" {
			t.Instruction = link(ctx, a.URL)
		}
	}
	return t, nil
}

// link is an address that opens the app of the wallet.
func link(ctx context.Context, address string) *commonv1.Instruction {
	// The customer follows it from our page, so it must not be a script.
	if !strings.HasPrefix(address, "https://") {
		slog.ErrorContext(ctx, "midtrans sent a link that is not https")
		return nil
	}
	return &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: address}}
}

// refused is true if the code says that Midtrans made no payment.
func refused(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return false
}

// parseTime returns nil without a time, which means that it is not known.
func parseTime(ctx context.Context, s string) *timestamppb.Timestamp {
	if s == "" {
		return nil
	}
	at, err := time.ParseInLocation(time.DateTime, s, jakarta)
	if err != nil {
		slog.WarnContext(ctx, "midtrans sent a time that we cannot read", "err", err)
		return nil
	}
	return timestamppb.New(at)
}

func failed(ctx context.Context, o providerv1.Outcome, code string, err error) *providerv1.CreateTransactionResponse {
	slog.WarnContext(ctx, "midtrans made no payment that we know of", "outcome", o, "code", code, "err", err)
	return &providerv1.CreateTransactionResponse{Outcome: o, ProviderCode: code}
}

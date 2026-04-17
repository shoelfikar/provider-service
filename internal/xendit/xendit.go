// Package xendit makes, finds and refunds payments at Xendit, by QRIS, a virtual
// account at BCA, OVO, DANA or ShopeePay.
package xendit

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// Address is where Xendit serves test mode and live mode. The key decides
// which one is used.
const Address = "https://api.xendit.co"

type Client struct {
	address, key string
	http         *http.Client
	// The slowest create in our sandbox tests took 15.6 seconds.
	createTimeout, findTimeout time.Duration
}

func New(address, key string) *Client {
	return &Client{
		address: address, key: key, createTimeout: 20 * time.Second, findTimeout: 5 * time.Second,
		// What another address answers says nothing about our create.
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

// channels are the methods that Create and Find know.
var channels = map[commonv1.Method]struct {
	code string
	// lifetime is set for a wallet. Xendit ignores expires_at for it, and does
	// not tell when the payment ends.
	lifetime time.Duration
}{
	commonv1.Method_METHOD_QRIS: {code: "QRIS"},
	commonv1.Method_METHOD_VA:   {code: "BCA_VIRTUAL_ACCOUNT"},
	// From the docs. The sandbox pays it at once, so we could not measure it.
	// https://docs.xendit.co/docs/ovo
	commonv1.Method_METHOD_OVO: {"OVO", 15 * time.Minute},
	// The sandbox ends both after 30 minutes, but the docs say 24 hours for DANA.
	// https://docs.xendit.co/docs/dana
	commonv1.Method_METHOD_DANA:      {"DANA", 30 * time.Minute},
	commonv1.Method_METHOD_SHOPEEPAY: {"SHOPEEPAY", 30 * time.Minute},
}

func (*Client) Supports(m commonv1.Method) bool {
	_, ok := channels[m]
	return ok
}

// Create sends one create and never repeats it. Xendit makes a new payment for
// every request, even with the same reference and Idempotency-Key.
// https://docs.xendit.co/apidocs/create-payment-request
func (c *Client) Create(ctx context.Context, r *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse {
	channel := channels[r.GetMethod()]
	properties := map[string]any{"expires_at": r.GetExpiresAt().AsTime().Format(time.RFC3339)}
	switch {
	case r.GetMethod() == commonv1.Method_METHOD_OVO:
		// Xendit only accepts a number that starts with + and the country.
		properties = map[string]any{"account_mobile_number": r.GetCustomerPhone()}
	case channel.lifetime > 0:
		// The sandbox ignores the address for a failure.
		properties = map[string]any{"success_return_url": r.GetReturnUrl(), "failure_return_url": r.GetReturnUrl()}
	case r.GetMethod() == commonv1.Method_METHOD_VA:
		// Required, but the sandbox answers with the name of our account instead.
		properties["display_name"] = "Payment Gateway"
	}
	body, err := json.Marshal(map[string]any{
		"reference_id":       r.GetReferenceId(),
		"type":               "PAY",
		"country":            "ID",
		"currency":           "IDR",
		"channel_code":       channel.code,
		"request_amount":     r.GetAmountIdr(),
		"channel_properties": properties,
	})
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	code, answer, sent, err := c.send(ctx, c.createTimeout, http.MethodPost, "/v3/payment_requests", body)
	if err != nil && !sent {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
	}
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}

	if code == http.StatusUnauthorized {
		slog.ErrorContext(ctx, "xendit refuses our key, so every payment fails until an admin fixes it")
	}
	switch code {
	case http.StatusOK, http.StatusCreated:
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return failed(ctx, providerv1.Outcome_OUTCOME_REJECTED, errorCode(code, answer), nil)
	default:
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, errorCode(code, answer), nil)
	}
	var p struct {
		ID          string `json:"payment_request_id"`
		ReferenceID string `json:"reference_id"`
		Amount      int64  `json:"request_amount"`
		Status      string
		FailureCode string `json:"failure_code"`
		Created     time.Time
		Properties  struct {
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"channel_properties"`
		Actions []struct{ Type, Descriptor, Value string }
	}
	if err := json.Unmarshal(answer, &p); err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}
	t := transaction(ctx, p.ID, p.Status, p.FailureCode, p.Amount, cmp.Or(p.Properties.ExpiresAt, linkEnd(r.GetMethod(), p.Created)))
	for _, a := range p.Actions {
		switch {
		case a.Value == "":
		case r.GetMethod() == commonv1.Method_METHOD_QRIS && a.Descriptor == "QR_STRING":
			t.Instruction = qrCode(a.Value)
		case r.GetMethod() == commonv1.Method_METHOD_VA && a.Descriptor == "VIRTUAL_ACCOUNT_NUMBER":
			t.Instruction = virtualAccount("BCA", a.Value)
		case channel.lifetime > 0 && a.Type == "REDIRECT_CUSTOMER" && (t.Instruction == nil || a.Descriptor == "WEB_URL"):
			t.Instruction = link(ctx, a.Value)
		}
	}
	// OVO asks the customer on the phone, so our page needs nothing.
	missing := t.Instruction == nil && r.GetMethod() != commonv1.Method_METHOD_OVO
	// A search can still find what is missing here.
	if p.ID == "" || p.ReferenceID != r.GetReferenceId() || t.Status == providerv1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED ||
		t.Status == providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING && missing {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", errors.New("the answer is incomplete"))
	}
	return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Transaction: t}
}

// Find returns an empty list only if Xendit says that it has nothing.
//
// Payments API v3 cannot search by reference, but this older list also has the
// payments of v3.
func (c *Client) Find(ctx context.Context, m commonv1.Method, referenceID string) ([]*providerv1.Transaction, error) {
	code, answer, _, err := c.send(ctx, c.findTimeout, http.MethodGet, "/payment_requests?reference_id="+url.QueryEscape(referenceID), nil)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("xendit refused a search: %s", errorCode(code, answer))
	}
	var list struct {
		Data []struct {
			ID          string
			ReferenceID string `json:"reference_id"`
			Amount      int64
			Status      string
			FailureCode string `json:"failure_code"`
			Created     time.Time
			Actions     []struct {
				URL     string
				URLType string `json:"url_type"`
			}
			PaymentMethod struct {
				Updated time.Time
				QRCode  struct {
					Properties struct {
						QRString  string    `json:"qr_string"`
						ExpiresAt time.Time `json:"expires_at"`
					} `json:"channel_properties"`
				} `json:"qr_code"`
				VirtualAccount struct {
					Bank       string `json:"channel_code"`
					Properties struct {
						Number    string    `json:"virtual_account_number"`
						ExpiresAt time.Time `json:"expires_at"`
					} `json:"channel_properties"`
				} `json:"virtual_account"`
			} `json:"payment_method"`
		}
		HasMore bool `json:"has_more"`
	}
	if err := json.Unmarshal(answer, &list); err != nil {
		return nil, fmt.Errorf("xendit search: %w", err)
	}
	// An error page without a list must not look like an empty one. We send one
	// create per reference, so a second page means that something else is wrong.
	if list.Data == nil || list.HasMore {
		return nil, errors.New("xendit search: the list is incomplete")
	}
	var found []*providerv1.Transaction
	for _, p := range list.Data {
		// Without this, a filter that Xendit ignores would give us the payments
		// of other customers.
		if p.ReferenceID != referenceID || p.ID == "" {
			return nil, errors.New("xendit search: the list has another payment")
		}
		qr, va := p.PaymentMethod.QRCode.Properties, p.PaymentMethod.VirtualAccount
		t := transaction(ctx, p.ID, p.Status, p.FailureCode, p.Amount, cmp.Or(qr.ExpiresAt, va.Properties.ExpiresAt, linkEnd(m, p.Created)))
		// The request itself keeps the time of its creation. Its payment method,
		// which no other request shares, changes when the customer pays.
		if at := p.PaymentMethod.Updated; t.Status == providerv1.TransactionStatus_TRANSACTION_STATUS_PAID && !at.IsZero() {
			t.PaidAt = timestamppb.New(at)
		}
		switch {
		case qr.QRString != "":
			t.Instruction = qrCode(qr.QRString)
		case va.Properties.Number != "":
			t.Instruction = virtualAccount(va.Bank, va.Properties.Number)
		}
		for _, a := range p.Actions {
			if channels[m].lifetime > 0 && a.URL != "" && (t.Instruction == nil || a.URLType == "WEB") {
				t.Instruction = link(ctx, a.URL)
			}
		}
		found = append(found, t)
	}
	return found, nil
}

// send returns the answer of Xendit. If there is an error, sent tells whether
// a part of the request may have left this process.
func (c *Client) send(ctx context.Context, timeout time.Duration, method, path string, body []byte) (code int, answer []byte, sent bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Our trace stays here. Xendit has no use for its ID.
	name, _, _ := strings.Cut(path, "?")
	if strings.HasPrefix(name, "/v3/payment_requests/") {
		name = "/v3/payment_requests/{id}"
	}
	ctx, span := otel.Tracer("provider-service").Start(ctx, "xendit "+method+" "+name, trace.WithSpanKind(trace.SpanKindClient))
	defer func() {
		if code != 0 {
			span.SetAttributes(attribute.Int("http.response.status_code", code))
		}
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
		} else if code >= 400 {
			span.SetStatus(codes.Error, "")
		}
		span.End()
	}()
	// Nothing is written before there is a connection, with TLS already set up.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, method, c.address+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, false, err
	}
	// net/http cannot repeat a request whose body it cannot read again.
	req.GetBody = nil
	req.SetBasicAuth(c.key, "")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.HasPrefix(path, "/v3/") {
		req.Header.Set("api-version", "2024-11-11")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, connected.Load(), err
	}
	defer res.Body.Close()
	answer, err = io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, answer, true, err
}

func qrCode(content string) *commonv1.Instruction {
	return &commonv1.Instruction{Kind: &commonv1.Instruction_QrString{QrString: content}}
}

func virtualAccount(bank, number string) *commonv1.Instruction {
	return &commonv1.Instruction{Kind: &commonv1.Instruction_VirtualAccount{VirtualAccount: &commonv1.VirtualAccount{Bank: bank, Number: number}}}
}

// link is a page of the wallet, or an address that opens its app. The web page
// comes first, because it works without the app.
func link(ctx context.Context, address string) *commonv1.Instruction {
	// The customer follows it from our page, so it must not be a script.
	if !strings.HasPrefix(address, "https://") {
		slog.ErrorContext(ctx, "xendit sent a link that is not https")
		return nil
	}
	return &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: address}}
}

// linkEnd is when the link of a wallet stops working.
func linkEnd(m commonv1.Method, created time.Time) time.Time {
	lifetime := channels[m].lifetime
	if lifetime == 0 || created.IsZero() {
		return time.Time{}
	}
	return created.Add(lifetime)
}

func transaction(ctx context.Context, id, status, failure string, amount int64, expires time.Time) *providerv1.Transaction {
	t := &providerv1.Transaction{ProviderTransactionId: id, AmountIdr: amount}
	switch {
	case status == "PENDING", status == "REQUIRES_ACTION", status == "ACCEPTING_PAYMENTS":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
	case status == "SUCCEEDED":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
	// The older list calls an expired payment failed.
	case status == "EXPIRED", status == "FAILED" && failure == "PAYMENT_METHOD_EXPIRED":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
	// A wallet link that nobody used fails without a code. DANA can still be paid
	// after that, and then the status becomes SUCCEEDED.
	case status == "FAILED" && failure == "" && !expires.IsZero() && time.Now().After(expires):
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
	case status == "FAILED", status == "CANCELED":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "unknown status from xendit", "status", status, "transaction_id", id)
	}
	if !expires.IsZero() {
		t.ExpiresAt = timestamppb.New(expires)
	}
	return t
}

func failed(ctx context.Context, o providerv1.Outcome, code string, err error) *providerv1.CreateTransactionResponse {
	slog.WarnContext(ctx, "xendit made no payment that we know of", "outcome", o, "code", code, "err", err)
	return &providerv1.CreateTransactionResponse{Outcome: o, ProviderCode: code}
}

func errorCode(status int, answer []byte) string {
	var e struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal(answer, &e) // a gateway in front of Xendit may answer in HTML
	return cmp.Or(e.Code, fmt.Sprintf("HTTP %d", status))
}

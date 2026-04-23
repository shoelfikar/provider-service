// Package doku makes and finds payments at DOKU, by QRIS, a virtual account at
// BCA, OVO, DANA or ShopeePay.
package doku

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/snap"
	"github.com/shoelfikar/provider-service/internal/wire"
)

// Address only serves the sandbox. The credentials do not show whether they are
// live, so only this address keeps us there.
const Address = "https://api-sandbox.doku.com"

var jakarta = time.FixedZone("WIB", 7*60*60)

type Client struct {
	address, clientID, secret  string
	merchantID, terminalID     string // only for QRIS
	snap                       *snap.Client
	createTimeout, findTimeout time.Duration
	ovoTimeout                 time.Duration
}

// New takes our private key as PKCS #8 in base64. The two IDs of QRIS may be
// empty, and then it takes no QRIS.
func New(address, clientID, secret, key, merchantID, terminalID string) (*Client, error) {
	rsaKey, err := snap.ParseKey("doku", key)
	if err != nil {
		return nil, err
	}
	return &Client{
		address: address, clientID: clientID, secret: secret, merchantID: merchantID, terminalID: terminalID, createTimeout: 20 * time.Second, findTimeout: 5 * time.Second,
		// DOKU answers after 70 seconds if the customer does nothing.
		ovoTimeout: 90 * time.Second,
		snap: &snap.Client{
			Provider: "doku", Address: address, TokenPath: "/authorization/v1/access-token/b2b", ClientID: clientID, Secret: secret,
			PartnerID: clientID, ChannelID: "H2H", Key: rsaKey,
		},
	}, nil
}

func (c *Client) Supports(m commonv1.Method) bool {
	if m == commonv1.Method_METHOD_QRIS {
		return c.merchantID != "" && c.terminalID != ""
	}
	return m != commonv1.Method_METHOD_UNSPECIFIED
}

// Create sends one create and never repeats it. Except for QRIS, the provider
// key is the ID of the payment, because only a search tells the one that DOKU
// has for a virtual account. DOKU makes one such payment for a key, also for two
// creates at once.
func (c *Client) Create(ctx context.Context, r *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse {
	if r.GetMethod() == commonv1.Method_METHOD_OVO {
		return c.createOVO(ctx, r)
	}
	// The caller waits as long as for one request, so the token shares the time.
	ctx, cancel := context.WithTimeout(ctx, c.createTimeout)
	defer cancel()
	token, reason, err := c.snap.Token(ctx)
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, reason, err)
	}
	expires := r.GetExpiresAt().AsTime().Truncate(time.Second)
	var path string
	var in map[string]any
	switch r.GetMethod() {
	case commonv1.Method_METHOD_QRIS:
		path, in = "/snap-adapter/b2b/v1.0/qr/qr-mpm-generate", c.qris(r, expires)
	case commonv1.Method_METHOD_VA:
		// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/virtual-account/bca-virtual-account.md
		path = "/virtual-accounts/bi-snap-va/v1.1/transfer-va/create-va"
		in = map[string]any{
			// The prefix that DOKU shares at BCA, in 8 characters. DOKU makes the rest
			// of the number after the 9.
			"partnerServiceId":      "   19008",
			"customerNo":            "9",
			"virtualAccountNo":      "   190089",
			"virtualAccountName":    "Payment Gateway",
			"trxId":                 r.GetReferenceId(),
			"totalAmount":           snap.IDR(r.GetAmountIdr()),
			"virtualAccountTrxType": "C", // no other amount
			"expiredDate":           snap.Format(expires),
			"additionalInfo":        map[string]any{"channel": "VIRTUAL_ACCOUNT_BCA", "virtualAccountConfig": map[string]any{"reusableStatus": false}},
		}
	default:
		channel := "EMONEY_DANA_SNAP"
		if r.GetMethod() == commonv1.Method_METHOD_SHOPEEPAY {
			channel = "EMONEY_SHOPEE_PAY_SNAP"
		}
		// ShopeePay takes one day at most, and the docs name no limit for DANA. The
		// minute is for a clock that differs.
		if latest := time.Now().Add(24*time.Hour - time.Minute).Truncate(time.Second); expires.After(latest) {
			expires = latest
		}
		// The docs are wrong about the path of ShopeePay and the form of urlParam.
		// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/e-wallet/dana.md
		path = "/direct-debit/core/v1/debit/payment-host-to-host"
		in = map[string]any{
			"partnerReferenceNo": r.GetReferenceId(),
			"pointOfInitiation":  "mweb",
			"validUpTo":          snap.Format(expires),
			"urlParam":           []any{map[string]any{"url": r.GetReturnUrl(), "type": "PAY_RETURN", "isDeepLink": "N"}},
			"amount":             snap.IDR(r.GetAmountIdr()),
			"additionalInfo":     map[string]any{"channel": channel, "orderTitle": "Payment"},
		}
	}
	code, answer, sent, err := c.snap.Post(ctx, path, token, r.GetProviderKey(), in)
	if err != nil {
		return lost(ctx, sent, err)
	}

	var p struct {
		Code string `json:"responseCode"`
		URL  string `json:"webRedirectUrl"`
		VA   struct {
			ReferenceID string `json:"trxId"`
			Number      string `json:"virtualAccountNo"`
		} `json:"virtualAccountData"`
		// Only read for QRIS.
		ID          string `json:"referenceNo"`
		ReferenceID string `json:"partnerReferenceNo"`
		QR          string `json:"qrContent"`
	}
	parseErr := json.Unmarshal(answer, &p)
	reason = cmp.Or(p.Code, fmt.Sprintf("HTTP %d", code))
	switch {
	case code == http.StatusOK:
	// DOKU can keep such a payment, but nobody got a number or a link to pay it.
	// With 4044708, DOKU does not know our merchant of QRIS, so there is no
	// payment.
	case refused(code), r.GetMethod() == commonv1.Method_METHOD_QRIS && code == http.StatusNotFound && p.Code == "4044708":
		return failed(ctx, providerv1.Outcome_OUTCOME_REJECTED, reason, nil)
	default:
		// Such as 409 for a key that was used, and 404 with code 4042718 for a
		// reference that already has a virtual account.
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, parseErr)
	}
	id := r.GetProviderKey()
	var instruction *commonv1.Instruction
	switch {
	case r.GetMethod() == commonv1.Method_METHOD_QRIS:
		// A search needs the ID of DOKU, so that is the ID of the payment.
		if id = p.ID; id != "" && p.QR != "" && p.ReferenceID == r.GetReferenceId() {
			instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_QrString{QrString: p.QR}}
		}
	case r.GetMethod() != commonv1.Method_METHOD_VA:
		instruction = link(ctx, p.URL)
	case p.VA.ReferenceID == r.GetReferenceId():
		instruction = account(p.VA.Number)
	}
	// A search can still find what is missing here.
	if parseErr != nil || !strings.HasPrefix(p.Code, "200") || instruction == nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, reason, cmp.Or(parseErr, errors.New("the answer is incomplete")))
	}
	return &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Transaction: &providerv1.Transaction{
		ProviderTransactionId: id, Status: providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING,
		AmountIdr: r.GetAmountIdr(), ExpiresAt: timestamppb.New(expires), Instruction: instruction,
	}}
}

// Find returns an empty list only if DOKU says that it has nothing. A reference
// can have several payments, but a search by it only gives one, so the payment
// of a webhook also needs a search by its own ID (E37). A payment by a wallet
// comes without its link (E29).
func (c *Client) Find(ctx context.Context, m commonv1.Method, referenceID, transactionID string) ([]*providerv1.Transaction, error) {
	if m == commonv1.Method_METHOD_OVO {
		transactionID = "" // a reference has one payment, see ovo.go
	}
	ctx, cancel := context.WithTimeout(ctx, c.findTimeout)
	defer cancel()
	if m == commonv1.Method_METHOD_QRIS {
		t, err := c.findQRIS(ctx, referenceID, transactionID)
		if err != nil {
			return nil, err
		}
		return []*providerv1.Transaction{t}, nil
	}
	var found []*providerv1.Transaction
	for _, id := range []string{referenceID, transactionID} {
		if id == "" || len(found) > 0 && found[0].GetProviderTransactionId() == id {
			continue
		}
		t, err := c.order(ctx, m, id, referenceID)
		if err != nil {
			return nil, err
		}
		if t != nil {
			found = append(found, t)
		}
	}
	return found, nil
}

// order takes the ID of a payment or its reference. It returns nil if DOKU has
// no such payment. SNAP cannot do this, because it only finds a virtual account
// by its number, which we do not know if the answer to the create was lost.
// https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/non-snap.md
func (c *Client) order(ctx context.Context, m commonv1.Method, id, referenceID string) (*providerv1.Transaction, error) {
	path := "/orders/v1/status/" + url.PathEscape(id)
	req, err := http.NewRequest(http.MethodGet, c.address+path, nil)
	if err != nil {
		return nil, err
	}
	request, timestamp := rand.Text(), time.Now().UTC().Format(time.RFC3339)
	mac := hmac.New(sha256.New, []byte(c.secret))
	fmt.Fprintf(mac, "Client-Id:%s\nRequest-Id:%s\nRequest-Timestamp:%s\nRequest-Target:%s", c.clientID, request, timestamp, path)
	req.Header.Set("Client-Id", c.clientID)
	req.Header.Set("Request-Id", request)
	req.Header.Set("Request-Timestamp", timestamp)
	req.Header.Set("Signature", "HMACSHA256="+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	code, answer, _, err := wire.Send(ctx, c.findTimeout, "doku GET /orders/v1/status/{id}", req)
	if err != nil {
		return nil, err
	}
	var p struct {
		Order struct {
			ReferenceID string  `json:"invoice_number"`
			Amount      float64 // DOKU writes 10000 or 10000.0
		}
		Transaction struct {
			ID     string `json:"original_request_id"`
			Status string
			Date   string
			Code   string `json:"service_code"` // only for a wallet
		}
		VA struct {
			Number  string `json:"virtual_account_number"`
			Expires string `json:"expired_date"`
		} `json:"virtual_account_info"`
		OVO   ovoPayment `json:"ovo_payment"`
		Error struct{ Code string }
	}
	if err := json.Unmarshal(answer, &p); err != nil {
		return nil, fmt.Errorf("doku search: HTTP %d: %w", code, err)
	}
	if code == http.StatusNotFound && p.Error.Code == "data_not_found" {
		return nil, nil
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("doku refused a search: HTTP %d, code %q", code, p.Error.Code)
	}
	if m == commonv1.Method_METHOD_OVO {
		p.Transaction.ID = referenceID // DOKU has none of its own
	}
	if p.Transaction.ID == "" || p.Order.ReferenceID != referenceID {
		return nil, errors.New("doku search: the answer has another payment")
	}
	if p.Order.Amount <= 0 || p.Order.Amount != math.Trunc(p.Order.Amount) {
		return nil, fmt.Errorf("doku search: the amount is %v", p.Order.Amount)
	}
	t := &providerv1.Transaction{ProviderTransactionId: p.Transaction.ID, AmountIdr: int64(p.Order.Amount), Instruction: account(p.VA.Number)}
	if m == commonv1.Method_METHOD_OVO {
		p.OVO.fill(ctx, t)
		return t, nil
	}
	t.ExpiresAt = date(ctx, p.VA.Expires)
	switch p.Transaction.Status {
	case "PENDING":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
	// A refund does not change that the customer has paid.
	case "SUCCESS", "REFUNDED", "PARTIAL_REFUNDED":
		if m == commonv1.Method_METHOD_VA {
			t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
			t.PaidAt = c.snap.Time(ctx, p.Transaction.Date)
			break
		}
		// 56 is a payment that the wallet told DOKU about, and 58 is a refund of
		// one. Some time after a payment is due, DOKU asks the wallet by itself,
		// which is 55. The sandbox then also calls unpaid payments a success, in
		// SNAP and in a webhook too. So 55 does not tell whether the customer paid
		// (E96).
		if code := p.Transaction.Code; code != "56" && code != "58" {
			slog.WarnContext(ctx, "doku calls a payment a success without word from the wallet, so it does not count", "service_code", code, "transaction_id", t.ProviderTransactionId)
			break
		}
		if err := c.settled(ctx, referenceID, t); err != nil {
			return nil, err
		}
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
	case "EXPIRED":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
	case "FAILED":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "unknown status from doku", "status", p.Transaction.Status, "transaction_id", p.Transaction.ID)
	}
	return t, nil
}

// settled takes the amount and the time of a paid payment by a wallet from SNAP.
// In the answer to order, a refund replaces both (E66).
// https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/snap.md
func (c *Client) settled(ctx context.Context, referenceID string, t *providerv1.Transaction) error {
	var p struct {
		ID     string     `json:"originalExternalId"`
		Amount snap.Money `json:"transAmount"`
		Paid   string     `json:"paidTime"`
	}
	err := c.ask(ctx, "/orders/v1.0/debit/status", map[string]any{"originalPartnerReferenceNo": referenceID, "serviceCode": "55"}, &p)
	if err != nil {
		return err
	}
	if p.ID != t.ProviderTransactionId {
		return errors.New("doku search: SNAP has another payment")
	}
	if t.AmountIdr, err = strconv.ParseInt(strings.TrimSuffix(p.Amount.Value, ".00"), 10, 64); err != nil {
		return fmt.Errorf("doku search: amount: %w", err)
	}
	t.PaidAt = c.snap.Time(ctx, p.Paid)
	return nil
}

// ask searches through SNAP. It fills out only if it returns no error.
func (c *Client) ask(ctx context.Context, path string, in map[string]any, out any) error {
	token, _, err := c.snap.Token(ctx)
	if err != nil {
		return err
	}
	code, answer, _, err := c.snap.Post(ctx, path, token, rand.Text(), in)
	if err != nil {
		return err
	}
	var p struct {
		Code string `json:"responseCode"`
	}
	if err := cmp.Or(json.Unmarshal(answer, &p), json.Unmarshal(answer, out)); err != nil {
		return fmt.Errorf("doku search: HTTP %d: %w", code, err)
	}
	if code != http.StatusOK || !strings.HasPrefix(p.Code, "200") {
		return fmt.Errorf("doku refused a search: HTTP %d, code %q", code, p.Code)
	}
	return nil
}

// rupiah reads an amount of SNAP, such as 10000.00.
func rupiah(m snap.Money) (int64, error) {
	amount, err := strconv.ParseInt(strings.TrimSuffix(m.Value, ".00"), 10, 64)
	if err != nil || amount <= 0 {
		return 0, fmt.Errorf("doku search: the amount is %q", m.Value)
	}
	return amount, nil
}

// FindRefunds comes with F5-T5f. Until then no refund is allowed at DOKU.
func (c *Client) FindRefunds(context.Context, string, string) (string, []*providerv1.Refund, error) {
	return "", nil, errors.New("no refunds at doku yet")
}

func (c *Client) Refund(context.Context, *providerv1.CreateRefundRequest) *providerv1.CreateRefundResponse {
	return &providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_NOT_SENT, ProviderCode: "UNSUPPORTED"}
}

// date reads a time without a zone. It returns nil if there is none.
func date(ctx context.Context, s string) *timestamppb.Timestamp {
	if s == "" {
		return nil
	}
	at, err := time.ParseInLocation("20060102150405", s, jakarta)
	if err != nil {
		slog.WarnContext(ctx, "doku sent a time that we cannot read", "err", err)
		return nil
	}
	return timestamppb.New(at)
}

// account returns nil without a number. SNAP writes it with spaces in front.
func account(number string) *commonv1.Instruction {
	if number = strings.TrimSpace(number); number == "" {
		return nil
	}
	return &commonv1.Instruction{Kind: &commonv1.Instruction_VirtualAccount{VirtualAccount: &commonv1.VirtualAccount{Bank: "BCA", Number: number}}}
}

// link is an address that opens the wallet.
func link(ctx context.Context, address string) *commonv1.Instruction {
	// The customer follows it from our page, so it must not be a script.
	if !strings.HasPrefix(address, "https://") {
		slog.ErrorContext(ctx, "doku sent a link that is not https")
		return nil
	}
	return &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: address}}
}

// refused tells whether the HTTP status of a create means that the customer
// cannot pay.
func refused(code int) bool {
	return code == http.StatusBadRequest || code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusTooManyRequests
}

// lost is for a create without an answer.
func lost(ctx context.Context, sent bool, err error) *providerv1.CreateTransactionResponse {
	if sent {
		return failed(ctx, providerv1.Outcome_OUTCOME_AMBIGUOUS, "", err)
	}
	return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, "", err)
}

func failed(ctx context.Context, o providerv1.Outcome, code string, err error) *providerv1.CreateTransactionResponse {
	slog.WarnContext(ctx, "doku made no payment that we know of", "outcome", o, "code", code, "err", err)
	return &providerv1.CreateTransactionResponse{Outcome: o, ProviderCode: code}
}

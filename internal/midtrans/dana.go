package midtrans

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/wire"
)

// DANAAddress only serves the sandbox. Live payments have another host.
const DANAAddress = "https://merchants.sbx.midtrans.com"

// DANA is only in BI-SNAP, the API standard of Bank Indonesia. That has its own
// address, credentials and form of answers.
type DANA struct {
	address, clientID, secret, partnerID string
	key                                  *rsa.PrivateKey

	mu    sync.Mutex
	token string
	renew time.Time
}

// NewDANA takes our private key as PKCS #8 in base64, which is a PEM file
// without its first and last line.
func NewDANA(address, clientID, secret, partnerID, key string) (*DANA, error) {
	der, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return nil, errors.New("the private key for midtrans is not base64")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("the private key for midtrans is not PKCS #8")
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the private key for midtrans is not RSA")
	}
	return &DANA{address: address, clientID: clientID, secret: secret, partnerID: partnerID, key: rsaKey}, nil
}

// snapMoney is an amount in every request and answer.
type snapMoney struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

// createDANA sends one create and never repeats it.
// https://docs.midtrans.com/reference/direct-debit-api-gopay
func (c *Client) createDANA(ctx context.Context, r *providerv1.CreateTransactionRequest) *providerv1.CreateTransactionResponse {
	// The caller waits as long as for one request, so the token shares the time.
	ctx, cancel := context.WithTimeout(ctx, c.createTimeout)
	defer cancel()
	token, reason, err := c.dana.accessToken(ctx)
	if err != nil {
		return failed(ctx, providerv1.Outcome_OUTCOME_NOT_SENT, reason, err)
	}
	expires := r.GetExpiresAt().AsTime()
	// Midtrans takes one day at most. The minute is for a clock that differs.
	if latest := time.Now().Add(24*time.Hour - time.Minute); expires.After(latest) {
		expires = latest
	}
	code, answer, sent, err := c.dana.post(ctx, "/v1.0/debit/payment-host-to-host", token, r.GetReferenceId(), map[string]any{
		"partnerReferenceNo": r.GetReferenceId(),
		"chargeToken":        token,
		"merchantId":         c.dana.partnerID,
		"validUpTo":          expires.In(jakarta).Format(time.RFC3339),
		"urlParams":          []any{map[string]any{"url": r.GetReturnUrl(), "type": "PAY_RETURN", "isDeeplink": "N"}},
		"payOptionDetails": []any{map[string]any{
			"payMethod":   "DANA",
			"payOption":   "DANA",
			"transAmount": snapMoney{fmt.Sprintf("%d.00", r.GetAmountIdr()), "IDR"},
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
	token, _, err := c.dana.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	code, answer, _, err := c.dana.post(ctx, "/v1.0/debit/status", token, rand.Text(), map[string]any{"originalExternalId": referenceID, "serviceCode": "54"})
	if err != nil {
		return nil, err
	}
	var p struct {
		Code        string    `json:"responseCode"`
		ID          string    `json:"originalReferenceNo"`
		ReferenceID string    `json:"originalPartnerReferenceNo"` // optional
		Status      string    `json:"latestTransactionStatus"`
		Amount      snapMoney `json:"transAmount"`
		Paid        string    `json:"paidTime"`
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
	t := &providerv1.Transaction{ProviderTransactionId: p.ID, AmountIdr: amount, ExpiresAt: snapTime(ctx, p.Info.Expires)}
	switch p.Status {
	case "03":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
	// A refund does not change that the customer has paid.
	case "00", "04":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
		t.PaidAt = snapTime(ctx, p.Paid)
	case "08":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
	case "05", "06", "09":
		t.Status = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	default:
		slog.WarnContext(ctx, "unknown status from midtrans", "status", p.Status, "transaction_id", p.ID)
	}
	return []*providerv1.Transaction{t}, nil
}

// accessToken returns the token that every request needs. Two calls at the same
// time may both ask for one, because Midtrans does not end the older one. The
// reason is what Midtrans answers instead of a token.
// https://docs.midtrans.com/reference/access-token-api
func (d *DANA) accessToken(ctx context.Context) (token, reason string, err error) {
	d.mu.Lock()
	token, renew := d.token, d.renew
	d.mu.Unlock()
	if token != "" && time.Now().Before(renew) {
		return token, "", nil
	}
	timestamp := time.Now().In(jakarta).Format(time.RFC3339)
	sum := sha256.Sum256([]byte(d.clientID + "|" + timestamp))
	signature, err := rsa.SignPKCS1v15(nil, d.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequest(http.MethodPost, d.address+"/v1.0/access-token/b2b", strings.NewReader(`{"grantType":"client_credentials"}`))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TIMESTAMP", timestamp)
	req.Header.Set("X-CLIENT-KEY", d.clientID)
	req.Header.Set("X-SIGNATURE", base64.StdEncoding.EncodeToString(signature))
	asked := time.Now()
	code, answer, _, err := wire.Send(ctx, 5*time.Second, "midtrans POST /v1.0/access-token/b2b", req)
	if err != nil {
		return "", "", err
	}
	var body struct {
		Code      string      `json:"responseCode"`
		Token     string      `json:"accessToken"`
		ExpiresIn json.Number `json:"expiresIn"`
	}
	parseErr := json.Unmarshal(answer, &body)
	if code != http.StatusOK || parseErr != nil || body.Token == "" {
		slog.ErrorContext(ctx, "midtrans gives us no token, so every DANA payment fails", "http_status", code, "code", body.Code)
		return "", cmp.Or(body.Code, fmt.Sprintf("HTTP %d", code)), errors.New("midtrans gave no token")
	}
	seconds, _ := body.ExpiresIn.Int64() // without a time, the next request asks again
	d.mu.Lock()
	d.token, d.renew = body.Token, asked.Add(time.Duration(seconds)*time.Second-time.Minute)
	d.mu.Unlock()
	return body.Token, "", nil
}

// post sends one signed request. The external ID must be a new one, except in a
// search, which finds a create by it.
// https://docs.midtrans.com/reference/signature-generation
func (d *DANA) post(ctx context.Context, path, token, externalID string, in map[string]any) (code int, answer []byte, sent bool, err error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, nil, false, err
	}
	req, err := http.NewRequest(http.MethodPost, d.address+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, false, err
	}
	timestamp := time.Now().In(jakarta).Format(time.RFC3339)
	mac := hmac.New(sha512.New, []byte(d.secret))
	fmt.Fprintf(mac, "POST:%s:%s:%x:%s", path, token, sha256.Sum256(body), timestamp)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-TIMESTAMP", timestamp)
	req.Header.Set("X-SIGNATURE", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-PARTNER-ID", d.partnerID)
	req.Header.Set("X-EXTERNAL-ID", externalID)
	req.Header.Set("CHANNEL-ID", "12345") // any five digits
	code, answer, sent, err = wire.Send(ctx, 20*time.Second, "midtrans POST "+path, req)
	if code == http.StatusUnauthorized {
		slog.ErrorContext(ctx, "midtrans refuses our access to DANA")
		// Maybe it ended the token early. The next request gets a new one.
		d.mu.Lock()
		if d.token == token {
			d.token = ""
		}
		d.mu.Unlock()
	}
	return code, answer, sent, err
}

// snapTime returns nil without a time, which means that it is not known.
func snapTime(ctx context.Context, s string) *timestamppb.Timestamp {
	if s == "" {
		return nil
	}
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		slog.WarnContext(ctx, "midtrans sent a time that we cannot read", "err", err)
		return nil
	}
	return timestamppb.New(at)
}

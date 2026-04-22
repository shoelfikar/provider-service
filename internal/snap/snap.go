// Package snap signs requests for SNAP, the API standard of Bank Indonesia.
// Midtrans and DOKU both have it, each with its own paths.
package snap

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/shoelfikar/provider-service/internal/wire"
)

var jakarta = time.FixedZone("WIB", 7*60*60)

// Client holds the credentials at one provider, and its token.
type Client struct {
	// Provider is the name in errors, logs and spans.
	Provider                               string
	Address, TokenPath                     string
	ClientID, Secret, PartnerID, ChannelID string
	Key                                    *rsa.PrivateKey

	mu    sync.Mutex
	token string
	renew time.Time
}

// ParseKey takes our private key as PKCS #8 in base64, which is a PEM file
// without its first and last line.
func ParseKey(provider, key string) (*rsa.PrivateKey, error) {
	der, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return nil, fmt.Errorf("the private key for %s is not base64", provider)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("the private key for %s is not PKCS #8", provider)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("the private key for %s is not RSA", provider)
	}
	return rsaKey, nil
}

// Money is an amount in every request and answer.
type Money struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

func IDR(amount int64) Money { return Money{fmt.Sprintf("%d.00", amount), "IDR"} }

// Format writes a time the way that SNAP wants it.
func Format(t time.Time) string { return t.In(jakarta).Format(time.RFC3339) }

// Time returns nil without a time, which means that it is not known.
func (c *Client) Time(ctx context.Context, s string) *timestamppb.Timestamp {
	if s == "" {
		return nil
	}
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		slog.WarnContext(ctx, "the provider sent a time that we cannot read", "provider", c.Provider, "err", err)
		return nil
	}
	return timestamppb.New(at)
}

// Token returns the token that every request needs. Two calls at the same time
// may both ask for one, because a new one does not end the older one. The reason
// is what the provider answers instead of a token.
func (c *Client) Token(ctx context.Context) (token, reason string, err error) {
	c.mu.Lock()
	token, renew := c.token, c.renew
	c.mu.Unlock()
	if token != "" && time.Now().Before(renew) {
		return token, "", nil
	}
	timestamp := Format(time.Now())
	sum := sha256.Sum256([]byte(c.ClientID + "|" + timestamp))
	signature, err := rsa.SignPKCS1v15(nil, c.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequest(http.MethodPost, c.Address+c.TokenPath, strings.NewReader(`{"grantType":"client_credentials"}`))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TIMESTAMP", timestamp)
	req.Header.Set("X-CLIENT-KEY", c.ClientID)
	req.Header.Set("X-SIGNATURE", base64.StdEncoding.EncodeToString(signature))
	asked := time.Now()
	code, answer, _, err := wire.Send(ctx, 5*time.Second, c.Provider+" POST "+c.TokenPath, req)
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
		slog.ErrorContext(ctx, "the provider gives us no token, so every payment that needs it fails", "provider", c.Provider, "http_status", code, "code", body.Code)
		return "", cmp.Or(body.Code, fmt.Sprintf("HTTP %d", code)), fmt.Errorf("%s gave no token", c.Provider)
	}
	seconds, _ := body.ExpiresIn.Int64() // without a time, the next request asks again
	c.mu.Lock()
	c.token, c.renew = body.Token, asked.Add(time.Duration(seconds)*time.Second-time.Minute)
	c.mu.Unlock()
	return body.Token, "", nil
}

// Post sends one signed request.
func (c *Client) Post(ctx context.Context, path, token, externalID string, in map[string]any) (code int, answer []byte, sent bool, err error) {
	// Go writes & as \u0026, but DOKU signs the character itself.
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(in); err != nil {
		return 0, nil, false, err
	}
	body.Truncate(body.Len() - 1) // the encoder ends with a newline
	timestamp := Format(time.Now())
	mac := hmac.New(sha512.New, []byte(c.Secret))
	fmt.Fprintf(mac, "POST:%s:%s:%x:%s", path, token, sha256.Sum256(body.Bytes()), timestamp)
	req, err := http.NewRequest(http.MethodPost, c.Address+path, &body)
	if err != nil {
		return 0, nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-TIMESTAMP", timestamp)
	req.Header.Set("X-SIGNATURE", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-PARTNER-ID", c.PartnerID)
	req.Header.Set("X-EXTERNAL-ID", externalID)
	req.Header.Set("CHANNEL-ID", c.ChannelID)
	code, answer, sent, err = wire.Send(ctx, 20*time.Second, c.Provider+" POST "+path, req)
	if code == http.StatusUnauthorized {
		// DOKU also sends this if only DANA refuses the payment.
		slog.ErrorContext(ctx, "the provider answers 401, maybe it refuses our access", "provider", c.Provider)
		// Maybe it ended the token early. The next request gets a new one.
		c.mu.Lock()
		if c.token == token {
			c.token = ""
		}
		c.mu.Unlock()
	}
	return code, answer, sent, err
}

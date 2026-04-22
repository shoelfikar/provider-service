package midtrans

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"

	"github.com/shoelfikar/provider-service/internal/snap"
)

// These are from the docs, because our account cannot make a DANA payment. The
// sandbox did send noDANA and the 401 for a create.
const (
	createdDANA = `{"responseCode":"2005400","responseMessage":"Successful","referenceNo":"tx-1","partnerReferenceNo":"ref1",
		"webRedirectUrl":"https://wallet.example/dana?token=1","appRedirectUrl":""}`
	foundDANA = `{"responseCode":"2005500","responseMessage":"Request has been processed successfully","originalPartnerReferenceNo":"ref1",
		"originalReferenceNo":"tx-1","originalExternalId":"ref1","serviceCode":"54","latestTransactionStatus":"03",
		"transAmount":{"value":"10000.00","currency":"IDR"},"additionalInfo":{"validUpTo":"2026-12-28T15:47:00+07:00"}}`
	noDANA = `{"responseCode":"4045501","responseMessage":"Transaction Not Found"}`
)

// testKey is made once, because that is slow.
var testKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

// snapServer checks every signature by itself, as Midtrans does, and counts the
// tokens that it gives and the other requests. The first token is token-1.
type snapServer struct {
	tokens, hits atomic.Int32
	expiresIn    string
	token        http.HandlerFunc // instead of a token
}

func (s *snapServer) client(t *testing.T, handle http.HandlerFunc) *Client {
	t.Helper()
	key, err := testKey()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.0/access-token/b2b", func(w http.ResponseWriter, r *http.Request) {
		n := s.tokens.Add(1)
		at := r.Header.Get("X-TIMESTAMP")
		signature, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-SIGNATURE"))
		sum := sha256.Sum256([]byte("client|" + at))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], signature); err != nil || r.Header.Get("X-CLIENT-KEY") != "client" || !strings.HasSuffix(at, "+07:00") {
			t.Errorf("token: %v with %v", err, r.Header)
		}
		if body, _ := io.ReadAll(r.Body); string(body) != `{"grantType":"client_credentials"}` {
			t.Errorf("token: got %s", body)
		}
		if s.token != nil {
			s.token(w, r)
			return
		}
		io.WriteString(w, `{"responseCode":"2007300","accessToken":"token-`+string('0'+rune(n))+`","tokenType":"Bearer","expiresIn":`+s.expiresIn+`}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256(body)
		mac := hmac.New(sha512.New, []byte("secret"))
		mac.Write([]byte("POST:" + r.URL.Path + ":" + token + ":" + hex.EncodeToString(sum[:]) + ":" + r.Header.Get("X-TIMESTAMP")))
		if r.Method != "POST" || !strings.HasPrefix(token, "token-") || r.Header.Get("X-SIGNATURE") != base64.StdEncoding.EncodeToString(mac.Sum(nil)) ||
			r.Header.Get("X-PARTNER-ID") != "partner" || len(r.Header.Get("CHANNEL-ID")) != 5 || r.Header.Get("X-EXTERNAL-ID") == "" {
			t.Errorf("got %s %s with %v", r.Method, r.URL, r.Header)
		}
		handle(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDANA(srv.URL, "client", "secret", "partner", base64.StdEncoding.EncodeToString(der))
	if err != nil {
		t.Fatal(err)
	}
	if s.expiresIn == "" {
		s.expiresIn = "900"
	}
	return New(srv.URL, "test-key", d)
}

func TestCreateDANA(t *testing.T) {
	for name, expires := range map[string]time.Duration{"an hour": time.Hour, "more than a day": 48 * time.Hour} {
		s := new(snapServer)
		var validUpTo time.Time
		c := s.client(t, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				ReferenceID string `json:"partnerReferenceNo"`
				Token       string `json:"chargeToken"`
				MerchantID  string `json:"merchantId"`
				Until       string `json:"validUpTo"`
				URLs        []struct{ URL, Type, IsDeeplink string }
				Options     []struct {
					PayMethod, PayOption string
					TransAmount          snap.Money
				} `json:"payOptionDetails"`
			}
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal([]byte(strings.Replace(string(body), "urlParams", "urls", 1)), &in); err != nil {
				t.Error(err)
			}
			if r.URL.Path != "/v1.0/debit/payment-host-to-host" || r.Header.Get("X-EXTERNAL-ID") != "ref1" || in.ReferenceID != "ref1" ||
				in.Token != "token-1" || in.MerchantID != "partner" || !strings.HasSuffix(in.Until, "+07:00") {
				t.Errorf("%s: got %s %s", name, r.URL, body)
			}
			if len(in.URLs) != 1 || in.URLs[0] != (struct{ URL, Type, IsDeeplink string }{"https://pay.example/kembali", "PAY_RETURN", "N"}) {
				t.Errorf("%s: got %+v", name, in.URLs)
			}
			if len(in.Options) != 1 || in.Options[0].PayMethod != "DANA" || in.Options[0].PayOption != "DANA" || in.Options[0].TransAmount != snap.IDR(10000) {
				t.Errorf("%s: got %+v", name, in.Options)
			}
			validUpTo, _ = time.Parse(time.RFC3339, in.Until)
			answer(200, createdDANA)(w, r)
		})
		r := request(dana)
		r.ExpiresAt = timestamppb.New(time.Now().Add(expires))
		got := c.Create(t.Context(), r)
		at := got.GetTransaction().GetExpiresAt().AsTime()
		if at.Truncate(time.Second) != validUpTo.UTC() || at.After(r.ExpiresAt.AsTime()) || time.Until(at) > 24*time.Hour || time.Until(at) < 59*time.Minute {
			t.Errorf("%s: it ends at %s, and Midtrans got %s", name, at, validUpTo)
		}
		want := &providerv1.Transaction{
			ProviderTransactionId: "tx-1", Status: providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING, AmountIdr: 10000, ExpiresAt: got.GetTransaction().GetExpiresAt(),
			Instruction: &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: "https://wallet.example/dana?token=1"}},
		}
		if got.Outcome != confirmed || !proto.Equal(got.Transaction, want) {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestCreateDANAFailures(t *testing.T) {
	refuse := func(http int, code string) http.HandlerFunc {
		return answer(http, `{"responseCode":"`+code+`","responseMessage":"No."}`)
	}
	for _, tt := range []struct {
		name   string
		handle http.HandlerFunc
		want   providerv1.Outcome
		code   string
	}{
		{"E13 timeout", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, ambiguous, ""},
		{"E14 connection lost", cut, ambiguous, ""},
		{"E15 500", refuse(500, "5005401"), ambiguous, "5005401"},
		{"E15 504", refuse(504, "5045400"), ambiguous, "5045400"},
		// The body must not turn an error of the gateway into a refusal.
		{"E15 500 with another code", refuse(500, "4015400"), ambiguous, "4015400"},
		{"E16 not JSON", answer(200, `{"responseCode":"2005400`), ambiguous, "HTTP 200"},
		{"E16 no code", answer(200, `{}`), ambiguous, "HTTP 200"},
		{"E16 no ID", answer(200, strings.Replace(createdDANA, "tx-1", "", 1)), ambiguous, "2005400"},
		{"E16 no link", answer(200, strings.Replace(createdDANA, "https://wallet.example/dana?token=1", "", 1)), ambiguous, "2005400"},
		{"E16 a bad link", answer(200, strings.Replace(createdDANA, "https:", "http:", 1)), ambiguous, "2005400"},
		{"E16 another reference", answer(200, strings.Replace(createdDANA, "ref1", "ref2", 1)), ambiguous, "2005400"},
		{"E17 400", refuse(400, "4005402"), rejected, "4005402"},
		{"E17 403", refuse(403, "4035415"), rejected, "4035415"},
		// What the sandbox sends us.
		{"E18 401 no access", refuse(401, "4015400"), rejected, "4015400"},
		{"E18 401 with HTTP 200", refuse(200, "4015400"), rejected, "4015400"},
		{"E19 429", answer(429, ``), rejected, "HTTP 429"},
		{"E20 409 the external ID has a payment", refuse(409, "4095400"), ambiguous, "4095400"},
		{"202 in progress", refuse(202, "2025400"), ambiguous, "2025400"},
		{"not in the table", refuse(404, "4045418"), ambiguous, "4045418"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := new(snapServer)
			c := s.client(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1.0/debit/status" {
					answer(404, noDANA)(w, r)
					return
				}
				tt.handle(w, r)
			})
			// Now there is a token and an open connection, see TestCreateFailures.
			if _, err := c.Find(t.Context(), dana, "ref1", ""); err != nil {
				t.Fatal(err)
			}
			c.createTimeout = 200 * time.Millisecond
			start := time.Now()
			got := c.Create(t.Context(), request(dana))
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("payment-service would not wait %s", took)
			}
			if got.Outcome != tt.want || got.ProviderCode != tt.code || got.Transaction != nil {
				t.Errorf("got %v", got)
			}
			if n := s.hits.Load() - 1; n != 1 {
				t.Errorf("sent %d creates", n)
			}
		})
	}
}

func TestToken(t *testing.T) {
	ok := func(w http.ResponseWriter, r *http.Request) { answer(200, createdDANA)(w, r) }
	twice := func(c *Client) {
		t.Helper()
		for range 2 {
			if got := c.Create(t.Context(), request(dana)); got.Outcome != confirmed {
				t.Errorf("got %v", got)
			}
		}
	}
	// The docs show the time as a string, and the sandbox sends a number. A token
	// that ends within a minute is not used again.
	for expiresIn, want := range map[string]int32{`900`: 1, `"900"`: 1, `60`: 2, `null`: 2} {
		s := &snapServer{expiresIn: expiresIn}
		twice(s.client(t, ok))
		if n := s.tokens.Load(); n != want {
			t.Errorf("%s: asked for %d tokens, want %d", expiresIn, n, want)
		}
	}

	// Without a token no create leaves us, so another provider may take it.
	for name, tt := range map[string]struct {
		token http.HandlerFunc
		code  string
	}{
		"refused":          {answer(401, `{"responseCode":"4017300","responseMessage":"Unauthorized. Signature"}`), "4017300"},
		"500":              {answer(500, `<html>`), "HTTP 500"},
		"500 with a token": {answer(500, `{"responseCode":"5007300","accessToken":"token-1","expiresIn":900}`), "5007300"},
		"no token":         {answer(200, `{"responseCode":"2007300"}`), "2007300"},
		"connection lost":  {cut, ""},
	} {
		s := &snapServer{token: tt.token}
		c := s.client(t, ok)
		if got := c.Create(t.Context(), request(dana)); got.Outcome != notSent || got.ProviderCode != tt.code {
			t.Errorf("%s: got %v", name, got)
		}
		if got, err := c.Find(t.Context(), dana, "ref1", ""); err == nil {
			t.Errorf("%s: a search found %v", name, got)
		}
		if n := s.hits.Load(); n != 0 {
			t.Errorf("%s: sent %d requests without a token", name, n)
		}
	}

	// A token that Midtrans ended early is dropped.
	s := new(snapServer)
	c := s.client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer token-1" {
			answer(401, `{"responseCode":"4015401","responseMessage":"Invalid Token (B2B)"}`)(w, r)
			return
		}
		ok(w, r)
	})
	if got := c.Create(t.Context(), request(dana)); got.Outcome != rejected {
		t.Errorf("got %v", got)
	}
	twice(c)
	if n := s.tokens.Load(); n != 2 {
		t.Errorf("asked for %d tokens", n)
	}
}

func TestFindDANA(t *testing.T) {
	with := func(old, new string) string {
		t.Helper()
		if !strings.Contains(foundDANA, old) {
			t.Fatalf("no %s in the answer", old)
		}
		return strings.Replace(foundDANA, old, new, 1)
	}
	want := proto.CloneOf(pending)
	want.Instruction = nil
	for _, tt := range []struct {
		status string
		want   providerv1.TransactionStatus
	}{
		{"03", providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING},
		{"00", providerv1.TransactionStatus_TRANSACTION_STATUS_PAID},
		{"04", providerv1.TransactionStatus_TRANSACTION_STATUS_PAID},
		{"05", providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED},
		{"06", providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED},
		{"08", providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED},
		{"09", providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED},
		{"99", providerv1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED},
	} {
		c := new(snapServer).client(t, func(w http.ResponseWriter, r *http.Request) {
			var in map[string]string
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.URL.Path != "/v1.0/debit/status" || len(in) != 2 || in["originalExternalId"] != "ref1" || in["serviceCode"] != "54" {
				t.Errorf("got %s %v, %v", r.URL, in, err)
			}
			if r.Header.Get("X-EXTERNAL-ID") == "ref1" {
				t.Error("the search has the ID of the create")
			}
			answer(200, strings.Replace(with(`Status":"03"`, `Status":"`+tt.status+`"`), `"additionalInfo"`, `"paidTime":"2026-12-28T15:46:00+07:00","additionalInfo"`, 1))(w, r)
		})
		want.Status, want.PaidAt = tt.want, nil
		if tt.want == providerv1.TransactionStatus_TRANSACTION_STATUS_PAID {
			want.PaidAt = timestamppb.New(time.Date(2026, 12, 28, 8, 46, 0, 0, time.UTC))
		}
		if got, err := c.Find(t.Context(), dana, "ref1", ""); err != nil || len(got) != 1 || !proto.Equal(got[0], want) {
			t.Errorf("%s: got %v, %v", tt.status, got, err)
		}
	}

	for name, handle := range map[string]http.HandlerFunc{
		"404":       answer(404, noDANA),
		"status 07": answer(200, with(`"03"`, `"07"`)),
	} {
		if got, err := new(snapServer).client(t, handle).Find(t.Context(), dana, "ref1", ""); err != nil || len(got) != 0 {
			t.Errorf("E30 %s: got %v, %v", name, got, err)
		}
	}
	// None of these may look like an empty list, because that ends an attempt.
	for name, handle := range map[string]http.HandlerFunc{
		"timeout":           func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"connection lost":   cut,
		"401":               answer(401, `{"responseCode":"4015500"}`),
		"500":               answer(500, `{"responseCode":"5005501"}`),
		"500 with a 404":    answer(500, noDANA),
		"another 404":       answer(404, `{"responseCode":"4045508"}`),
		"404 in HTML":       answer(404, `<html>`),
		"no code":           answer(200, `{}`),
		"no ID":             answer(200, with("tx-1", "")),
		"another reference": answer(200, with(`ReferenceNo":"ref1"`, `ReferenceNo":"ref2"`)),
		"no amount":         answer(200, with("10000.00", "")),
	} {
		c := new(snapServer).client(t, handle)
		c.findTimeout = 200 * time.Millisecond
		start := time.Now()
		if got, err := c.Find(t.Context(), dana, "ref1", ""); err == nil || time.Since(start) > 3*time.Second {
			t.Errorf("E33 %s: got %v, %v after %s", name, got, err, time.Since(start))
		}
	}
	// A payment can outlive the credentials.
	if got, err := New("", "test-key", nil).Find(t.Context(), dana, "ref1", ""); err == nil {
		t.Errorf("without credentials: got %v", got)
	}
}

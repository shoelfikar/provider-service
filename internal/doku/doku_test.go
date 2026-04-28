package doku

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
)

// The IDs such as E13 are the rows of docs/FAILURES.md in payment-platform.

// Answers of the sandbox, without the fields that we do not read.
const (
	createdVA = `{"responseCode":"2002700","responseMessage":"Successful","virtualAccountData":{"partnerServiceId":"   19008","customerNo":"90000211732",
		"virtualAccountNo":"   1900890000211732","trxId":"ref1","totalAmount":{"value":"10000.00","currency":"IDR"},"expiredDate":"2026-12-28T19:30:52+07:00"}}`
	createdWallet = `{"responseCode":"2005400","responseMessage":"Successful","referenceNo":"doku-1","webRedirectUrl":"https://wallet.example/pay?token=1"}`
	// Not an answer of the sandbox, but made from the docs, as all of QRIS.
	createdQR = `{"responseCode":"2004700","responseMessage":"Successful","referenceNo":"doku-1","partnerReferenceNo":"ref1","qrContent":"000201qr","terminalId":"terminal"}`
	foundVA   = `{"order":{"invoice_number":"ref1","amount":10000},"transaction":{"status":"PENDING","original_request_id":"key1"},"acquirer":{"id":"BCA"},
		"virtual_account_info":{"virtual_account_number":"1900890000211732","created_date":"20261227195909","expired_date":"20261228195908","reusable_status":false}}`
	// The date is there before the customer pays.
	foundWallet = `{"order":{"invoice_number":"ref1","amount":10000.0},"transaction":{"status":"PENDING","type":"SALE","date":"2026-12-27T12:59:05Z",
		"original_request_id":"key1","service_code":"54"},"acquirer":{"id":"DANA"},"channel":{"id":"EMONEY_DANA"}}`
	settled = `{"responseCode":"2005500","responseMessage":"Successful","originalPartnerReferenceNo":"ref1","originalReferenceNo":"doku-1",
		"originalExternalId":"key1","serviceCode":"55","latestTransactionStatus":"00","transactionStatusDesc":"SUCCESS","originalResponseCode":"2005400",
		"paidTime":"2026-12-27T19:40:12+07:00","transAmount":{"value":"10000.00","currency":"IDR"}}`
	noOrder = `{"error":{"code":"data_not_found","type":"not_found","message":"Invoice Number or Req ID not found"}}`

	createVA     = "/virtual-accounts/bi-snap-va/v1.1/transfer-va/create-va"
	createWallet = "/direct-debit/core/v1/debit/payment-host-to-host"
	createQR     = "/snap-adapter/b2b/v1.0/qr/qr-mpm-generate"
	settle       = "/orders/v1.0/debit/status"
	findOrder    = "/orders/v1/status/"

	notSent   = providerv1.Outcome_OUTCOME_NOT_SENT
	confirmed = providerv1.Outcome_OUTCOME_CONFIRMED
	rejected  = providerv1.Outcome_OUTCOME_REJECTED
	ambiguous = providerv1.Outcome_OUTCOME_AMBIGUOUS
	va        = commonv1.Method_METHOD_VA
	qris      = commonv1.Method_METHOD_QRIS
	dana      = commonv1.Method_METHOD_DANA
	shopeepay = commonv1.Method_METHOD_SHOPEEPAY

	waiting = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
	paid    = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
	expired = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
	failure = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
	strange = providerv1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED
)

// testKey is made once, because that is slow.
var testKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

func request(m commonv1.Method) *providerv1.CreateTransactionRequest {
	return &providerv1.CreateTransactionRequest{Method: m, ReferenceId: "ref1", ProviderKey: "key1", AmountIdr: 10000,
		ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)), ReturnUrl: "https://pay.example/kembali?a=1&b=2"}
}

func answer(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func cut(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func hang(_ http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	<-r.Context().Done()
}

// server checks every signature by itself, as DOKU does, and counts what is not
// a request for a token.
func server(t *testing.T, handle http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	key, err := testKey()
	if err != nil {
		t.Fatal(err)
	}
	hits := new(atomic.Int32)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorization/v1/access-token/b2b", func(w http.ResponseWriter, r *http.Request) {
		signature, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-SIGNATURE"))
		sum := sha256.Sum256([]byte("client|" + r.Header.Get("X-TIMESTAMP")))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], signature); err != nil || r.Header.Get("X-CLIENT-KEY") != "client" {
			t.Errorf("token: %v with %v", err, r.Header)
		}
		io.WriteString(w, `{"responseCode":"2007300","responseMessage":"Successful","accessToken":"token-1","tokenType":"Bearer","expiresIn":900,"additionalInfo":""}`)
	})
	mux.HandleFunc("POST /", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		sum := sha256.Sum256(body)
		mac := hmac.New(sha512.New, []byte("secret"))
		mac.Write([]byte("POST:" + r.URL.Path + ":token-1:" + hex.EncodeToString(sum[:]) + ":" + r.Header.Get("X-TIMESTAMP")))
		if r.Header.Get("Authorization") != "Bearer token-1" || r.Header.Get("X-SIGNATURE") != base64.StdEncoding.EncodeToString(mac.Sum(nil)) ||
			r.Header.Get("X-PARTNER-ID") != "client" || r.Header.Get("CHANNEL-ID") != "H2H" || !strings.HasSuffix(r.Header.Get("X-TIMESTAMP"), "+07:00") {
			t.Errorf("got %s with %v", r.URL, r.Header)
		}
		handle(w, r)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h := r.Header
		mac := hmac.New(sha256.New, []byte("secret"))
		mac.Write([]byte("Client-Id:client\nRequest-Id:" + h.Get("Request-Id") + "\nRequest-Timestamp:" + h.Get("Request-Timestamp") + "\nRequest-Target:" + r.URL.Path))
		if h.Get("Client-Id") != "client" || h.Get("Request-Id") == "" || !strings.HasSuffix(h.Get("Request-Timestamp"), "Z") ||
			h.Get("Signature") != "HMACSHA256="+base64.StdEncoding.EncodeToString(mac.Sum(nil)) {
			t.Errorf("got %s with %v", r.URL, h)
		}
		handle(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return client(t, srv.URL), hits
}

func client(t *testing.T, address string) *Client {
	t.Helper()
	key, err := testKey()
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(address, "client", "secret", base64.StdEncoding.EncodeToString(der), "merchant", "terminal")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func redirect(address string) *commonv1.Instruction {
	return &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: address}}
}

func number(n string) *commonv1.Instruction {
	return &commonv1.Instruction{Kind: &commonv1.Instruction_VirtualAccount{VirtualAccount: &commonv1.VirtualAccount{Bank: "BCA", Number: n}}}
}

func TestSupports(t *testing.T) {
	c := client(t, "")
	for _, ids := range [][2]string{{"", ""}, {"merchant", ""}, {"", "terminal"}, {"merchant", "terminal"}} {
		c.merchantID, c.terminalID = ids[0], ids[1]
		both := ids[0] != "" && ids[1] != ""
		for n := range commonv1.Method_name {
			m := commonv1.Method(n)
			if got, want := c.Supports(m), m == va || m == ovo || m == dana || m == shopeepay || m == qris && both; got != want {
				t.Errorf("%s with %q: got %v", m, ids, got)
			}
		}
	}
}

func TestCreate(t *testing.T) {
	const wallet = `{"additionalInfo":{"channel":"CHANNEL","orderTitle":"Payment"},"amount":{"value":"10000.00","currency":"IDR"},"partnerReferenceNo":"ref1",` +
		`"pointOfInitiation":"mweb","urlParam":[{"isDeepLink":"N","type":"PAY_RETURN","url":"https://pay.example/kembali?a=1&b=2"}],"validUpTo":"TIME"}`
	qr := &commonv1.Instruction{Kind: &commonv1.Instruction_QrString{QrString: "000201qr"}}
	for _, tt := range []struct {
		name         string
		method       commonv1.Method
		ttl, longest time.Duration
		path, body   string
		answer       string
		want         *commonv1.Instruction
		id           string
	}{
		{"VA", va, 48 * time.Hour, 48 * time.Hour, createVA,
			`{"additionalInfo":{"channel":"VIRTUAL_ACCOUNT_BCA","virtualAccountConfig":{"reusableStatus":false}},"customerNo":"9","expiredDate":"TIME",` +
				`"partnerServiceId":"   19008","totalAmount":{"value":"10000.00","currency":"IDR"},"trxId":"ref1","virtualAccountName":"Payment Gateway",` +
				`"virtualAccountNo":"   190089","virtualAccountTrxType":"C"}`, createdVA, number("1900890000211732"), "key1"},
		// DOKU would give a code without validityPeriod 30 days.
		{"QRIS", qris, 48 * time.Hour, 48 * time.Hour, createQR,
			`{"additionalInfo":{"feeType":"1","postalCode":"12190"},"amount":{"value":"10000.00","currency":"IDR"},"merchantId":"merchant",` +
				`"partnerReferenceNo":"ref1","terminalId":"terminal","validityPeriod":"TIME"}`, createdQR, qr, "doku-1"},
		{"DANA", dana, time.Hour, time.Hour, createWallet, strings.Replace(wallet, "CHANNEL", "EMONEY_DANA_SNAP", 1), createdWallet, redirect("https://wallet.example/pay?token=1"), "key1"},
		{"ShopeePay", shopeepay, time.Hour, time.Hour, createWallet, strings.Replace(wallet, "CHANNEL", "EMONEY_SHOPEE_PAY_SNAP", 1), createdWallet, redirect("https://wallet.example/pay?token=1"), "key1"},
		{"ShopeePay for two days", shopeepay, 48 * time.Hour, 24 * time.Hour, createWallet, strings.Replace(wallet, "CHANNEL", "EMONEY_SHOPEE_PAY_SNAP", 1), createdWallet, redirect("https://wallet.example/pay?token=1"), "key1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var ends time.Time
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var in struct{ ExpiredDate, ValidUpTo, ValidityPeriod string }
				if err := json.Unmarshal(raw, &in); err != nil {
					t.Error(err)
				}
				at := in.ExpiredDate + in.ValidUpTo + in.ValidityPeriod
				ends, _ = time.Parse(time.RFC3339, at)
				// DOKU refuses the signature if the & is written as \u0026.
				if want := strings.Replace(tt.body, "TIME", at, 1); r.URL.Path != tt.path || string(raw) != want || !strings.HasSuffix(at, "+07:00") {
					t.Errorf("got %s\n%s, want\n%s", r.URL, raw, want)
				}
				if got := r.Header.Get("X-EXTERNAL-ID"); got != "key1" {
					t.Errorf("the external ID is %q", got)
				}
				answer(200, tt.answer)(w, r)
			})
			r := request(tt.method)
			r.ExpiresAt = timestamppb.New(time.Now().Add(tt.ttl))
			got := c.Create(t.Context(), r)
			want := &providerv1.Transaction{ProviderTransactionId: tt.id, Status: waiting, AmountIdr: 10000, Instruction: tt.want, ExpiresAt: timestamppb.New(ends)}
			if got.Outcome != confirmed || !proto.Equal(got.Transaction, want) {
				t.Errorf("got %v", got)
			}
			if left := time.Until(ends); left > tt.longest || left < tt.longest-2*time.Minute {
				t.Errorf("it ends in %s", left)
			}
			if hits.Load() != 1 {
				t.Errorf("sent %d requests", hits.Load())
			}
		})
	}
}

func TestCreateFailures(t *testing.T) {
	refuse := func(http int, code string) http.HandlerFunc {
		return answer(http, `{"responseCode":"`+code+`","responseMessage":"No."}`)
	}
	change := func(body, old, new string) http.HandlerFunc {
		if !strings.Contains(body, old) {
			t.Fatalf("no %s in the answer", old)
		}
		return answer(200, strings.Replace(body, old, new, 1))
	}
	for _, tt := range []struct {
		name   string
		method commonv1.Method
		handle http.HandlerFunc
		want   providerv1.Outcome
		code   string
	}{
		{"E13 timeout", va, hang, ambiguous, ""},
		{"E14 connection lost", va, cut, ambiguous, ""},
		{"E14 connection lost inside the answer", va, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			answer(200, createdVA)(w, r)
		}, ambiguous, ""},
		{"E15 500", dana, refuse(500, "5005400"), ambiguous, "5005400"},
		{"E15 502 in HTML", va, answer(502, `<html>`), ambiguous, "HTTP 502"},
		// The body must not turn an error of the gateway into a refusal.
		{"E15 500 with another code", va, refuse(500, "4012700"), ambiguous, "4012700"},
		{"E16 not JSON", va, answer(200, `{"responseCode":"2002700`), ambiguous, "HTTP 200"},
		{"E16 no code", va, change(createdVA, "2002700", ""), ambiguous, "HTTP 200"},
		{"E16 another code", dana, change(createdWallet, "2005400", "2025400"), ambiguous, "2025400"},
		{"E16 no number", va, change(createdVA, "   1900890000211732", "   "), ambiguous, "2002700"},
		{"E16 another reference", va, change(createdVA, "ref1", "ref2"), ambiguous, "2002700"},
		{"E16 no link", dana, change(createdWallet, "https://wallet.example/pay?token=1", ""), ambiguous, "2005400"},
		{"E16 a bad link", shopeepay, change(createdWallet, "https:", "javascript:"), ambiguous, "2005400"},
		{"E17 400", dana, refuse(400, "4005402"), rejected, "4005402"},
		{"E17 403 too much", shopeepay, refuse(403, "4035415"), rejected, "4035415"},
		{"E18 401", va, refuse(401, "4012700"), rejected, "4012700"},
		{"E19 429", va, answer(429, ``), rejected, "HTTP 429"},
		{"E20 408", va, answer(408, ``), ambiguous, "HTTP 408"},
		{"E20 409 the reference has a payment", dana, refuse(409, "4095401"), ambiguous, "4095401"},
		{"E25 the reference has a number", va, refuse(404, "4042718"), ambiguous, "4042718"},
		{"E26 the key has a payment", va, refuse(409, "4092700"), ambiguous, "4092700"},
		{"404 in HTML", va, answer(404, `<html>`), ambiguous, "HTTP 404"},
		{"202", dana, refuse(202, "2025400"), ambiguous, "2025400"},
		{"QRIS timeout", qris, hang, ambiguous, ""},
		{"QRIS connection lost", qris, cut, ambiguous, ""},
		{"QRIS unknown merchant", qris, refuse(404, "4044708"), rejected, "4044708"},
		{"the code of an unknown merchant for a VA", va, refuse(404, "4044708"), ambiguous, "4044708"},
		{"QRIS another 404", qris, refuse(404, "4044701"), ambiguous, "4044701"},
		{"QRIS 404 in HTML", qris, answer(404, `<html>`), ambiguous, "HTTP 404"},
		{"QRIS 500 with the code of an unknown merchant", qris, refuse(500, "4044708"), ambiguous, "4044708"},
		{"QRIS 200 with the code of an unknown merchant", qris, refuse(200, "4044708"), ambiguous, "4044708"},
		{"QRIS 400", qris, refuse(400, "4004701"), rejected, "4004701"},
		{"QRIS 401", qris, refuse(401, "4014700"), rejected, "4014700"},
		{"QRIS 403", qris, refuse(403, "4034700"), rejected, "4034700"},
		{"QRIS 429", qris, answer(429, ``), rejected, "HTTP 429"},
		{"QRIS 408", qris, answer(408, ``), ambiguous, "HTTP 408"},
		{"QRIS 409", qris, refuse(409, "4094700"), ambiguous, "4094700"},
		{"QRIS 500", qris, refuse(500, "5004700"), ambiguous, "5004700"},
		{"QRIS no code", qris, change(createdQR, "2004700", ""), ambiguous, "HTTP 200"},
		{"QRIS another code", qris, change(createdQR, "2004700", "2024700"), ambiguous, "2024700"},
		{"QRIS no ID", qris, change(createdQR, "doku-1", ""), ambiguous, "2004700"},
		{"QRIS no reference", qris, change(createdQR, `"partnerReferenceNo":"ref1",`, ""), ambiguous, "2004700"},
		{"QRIS another reference", qris, change(createdQR, "ref1", "ref2"), ambiguous, "2004700"},
		{"QRIS no QR string", qris, change(createdQR, "000201qr", ""), ambiguous, "2004700"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				tt.handle(w, r)
			})
			// net/http repeats some requests, but only on a connection that it has
			// used before.
			if _, _, err := c.snap.Token(t.Context()); err != nil {
				t.Fatal(err)
			}
			c.createTimeout = 200 * time.Millisecond
			start := time.Now()
			got := c.Create(t.Context(), request(tt.method))
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("payment-service would not wait %s", took)
			}
			if got.Outcome != tt.want || got.ProviderCode != tt.code || got.Transaction != nil {
				t.Errorf("got %v", got)
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("sent %d creates", n)
			}
		})
	}
	closed := httptest.NewServer(nil)
	closed.Close()
	if got := client(t, closed.URL).Create(t.Context(), request(va)); got.Outcome != notSent {
		t.Errorf("E10: got %v", got)
	}
	// The token comes from memory here, so only the create fails.
	c, _ := server(t, answer(200, createdVA))
	if _, _, err := c.snap.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.snap.Address = closed.URL
	if got := c.Create(t.Context(), request(va)); got.Outcome != notSent {
		t.Errorf("E10 with a token: got %v", got)
	}
}

// with changes an answer and fails if there was nothing to change.
func with(t *testing.T, body string, changes ...string) string {
	t.Helper()
	for i := 0; i < len(changes); i += 2 {
		if !strings.Contains(body, changes[i]) {
			t.Fatalf("no %s in the answer", changes[i])
		}
		body = strings.Replace(body, changes[i], changes[i+1], 1)
	}
	return body
}

func TestFindVA(t *testing.T) {
	for status, want := range map[string]providerv1.TransactionStatus{
		"PENDING": waiting, "SUCCESS": paid, "REFUNDED": paid, "PARTIAL_REFUNDED": paid, "EXPIRED": expired, "FAILED": failure, "TIMEOUT": strange,
	} {
		c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != findOrder+"ref1" {
				t.Errorf("got %s", r.URL)
			}
			// The date only means a payment if the status says so.
			answer(200, with(t, foundVA, "PENDING", status, `"original_request_id"`, `"date":"2026-12-27T12:59:33Z","original_request_id"`))(w, r)
		})
		tx := &providerv1.Transaction{ProviderTransactionId: "key1", Status: want, AmountIdr: 10000, Instruction: number("1900890000211732"),
			ExpiresAt: timestamppb.New(time.Date(2026, 12, 28, 12, 59, 8, 0, time.UTC))}
		if want == paid {
			tx.PaidAt = timestamppb.New(time.Date(2026, 12, 27, 12, 59, 33, 0, time.UTC))
		}
		if got, err := c.Find(t.Context(), va, "ref1", "key1"); err != nil || len(got) != 1 || !proto.Equal(got[0], tx) {
			t.Errorf("%s: got %v, %v", status, got, err)
		}
		if hits.Load() != 1 {
			t.Errorf("%s: sent %d requests", status, hits.Load())
		}
	}

	// What a paid number has, and the ways to write an amount in JSON.
	for old, new := range map[string]string{`"20261228195908"`: `null`, `:10000}`: `:10000.0}`, `"amount":10000`: `"amount":1.0E4`} {
		c, _ := server(t, answer(200, with(t, foundVA, old, new)))
		if got, err := c.Find(t.Context(), va, "ref1", ""); err != nil || len(got) != 1 || got[0].AmountIdr != 10000 {
			t.Errorf("%s: got %v, %v", new, got, err)
		}
	}
}

func TestFindWallet(t *testing.T) {
	for _, tt := range []struct {
		status, code string
		want         providerv1.TransactionStatus
	}{
		{"PENDING", "54", waiting},
		{"SUCCESS", "56", paid},
		{"SUCCESS", "58", paid},
		{"REFUNDED", "58", paid},
		// The customer may not have paid these (E96).
		{"SUCCESS", "55", strange},
		{"SUCCESS", "54", strange},
		{"SUCCESS", "", strange},
		{"FAILED", "55", failure},
		{"EXPIRED", "55", expired},
		{"TIMEOUT", "55", strange},
	} {
		c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path == findOrder+"ref1" {
				// After a refund, this has the amount and the time of the refund.
				answer(200, with(t, foundWallet, "PENDING", tt.status, `"54"`, `"`+tt.code+`"`, "10000.0", "3000.0"))(w, r)
				return
			}
			if r.URL.Path != settle || string(body) != `{"originalPartnerReferenceNo":"ref1","serviceCode":"55"}` {
				t.Errorf("got %s %s", r.URL, body)
			}
			if id := r.Header.Get("X-EXTERNAL-ID"); id == "" || id == "key1" {
				t.Errorf("the external ID of the search is %q", id)
			}
			answer(200, settled)(w, r)
		})
		tx, requests := &providerv1.Transaction{ProviderTransactionId: "key1", Status: tt.want, AmountIdr: 3000}, int32(1)
		if tt.want == paid {
			tx.AmountIdr, requests = 10000, 2
			tx.PaidAt = timestamppb.New(time.Date(2026, 12, 27, 12, 40, 12, 0, time.UTC))
		}
		if got, err := c.Find(t.Context(), shopeepay, "ref1", "key1"); err != nil || len(got) != 1 || !proto.Equal(got[0], tx) {
			t.Errorf("%+v: got %v, %v", tt, got, err)
		}
		if hits.Load() != requests {
			t.Errorf("%+v: sent %d requests", tt, hits.Load())
		}
	}

	// Without the amount that was paid, the payment must wait.
	for name, handle := range map[string]http.HandlerFunc{
		"connection lost": cut,
		"timeout":         hang,
		"404":             answer(404, `{"responseCode":"4045501","responseMessage":"Transaction Not Found"}`),
		"500":             answer(500, settled),
		"not JSON":        answer(200, `<html>`),
		"another code":    answer(200, with(t, settled, "2005500", "5005500")),
		"another payment": answer(200, with(t, settled, "key1", "key2")),
		"no amount":       answer(200, with(t, settled, "10000.00", "")),
		"zero":            answer(200, with(t, settled, "10000.00", "0.00")),
		"negative":        answer(200, with(t, settled, "10000.00", "-10000.00")),
	} {
		c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == settle {
				handle(w, r)
				return
			}
			answer(200, with(t, foundWallet, "PENDING", "SUCCESS", `"54"`, `"56"`))(w, r)
		})
		c.findTimeout = 300 * time.Millisecond
		start := time.Now()
		if got, err := c.Find(t.Context(), dana, "ref1", ""); err == nil || time.Since(start) > 3*time.Second {
			t.Errorf("%s: got %v, %v after %s", name, got, err, time.Since(start))
		}
	}
}

// Two payments can have one reference (E37). The search by it finds only key1.
func TestFindTwo(t *testing.T) {
	for m, found := range map[commonv1.Method]string{va: foundVA, dana: foundWallet} {
		for name, tt := range map[string]struct {
			first, second http.HandlerFunc
			want          string
		}{
			"both":              {answer(200, found), answer(200, with(t, found, "key1", "key2")), "key1 key2"},
			"only the second":   {answer(404, noOrder), answer(200, with(t, found, "key1", "key2")), "key2"},
			"only the first":    {answer(200, found), answer(404, noOrder), "key1"},
			"another reference": {answer(200, found), answer(200, with(t, found, "key1", "key2", "ref1", "ref2")), "error"},
			"no answer":         {answer(200, found), cut, "error"},
		} {
			c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == findOrder+"key2" {
					tt.second(w, r)
					return
				}
				tt.first(w, r)
			})
			list, err := c.Find(t.Context(), m, "ref1", "key2")
			var ids []string
			for _, t := range list {
				ids = append(ids, t.GetProviderTransactionId())
			}
			got := strings.Join(ids, " ")
			if err != nil {
				got = "error"
			}
			if got != tt.want {
				t.Errorf("%s, %s: got %q, %v", m, name, got, err)
			}
		}
	}
}

func TestFindFailures(t *testing.T) {
	c, _ := server(t, answer(404, noOrder))
	if got, err := c.Find(t.Context(), va, "ref1", ""); err != nil || len(got) != 0 {
		t.Errorf("E30: got %v, %v", got, err)
	}
	// None of these may look like an empty list, because that ends an attempt.
	for name, handle := range map[string]http.HandlerFunc{
		"timeout":            hang,
		"connection lost":    cut,
		"wrong signature":    answer(400, `{"error":{"code":"invalid_signature","message":"Invalid Header Signature","type":"invalid_request_error"}}`),
		"500":                answer(500, `{"error":{}}`),
		"500 with a 404":     answer(500, noOrder),
		"500 with a payment": answer(500, foundVA),
		"another 404":        answer(404, `{"error":{"code":"no_route"}}`),
		"404 in HTML":        answer(404, `<html>`),
		"empty":              answer(200, `{}`),
		"no ID":              answer(200, with(t, foundVA, "key1", "")),
		"another reference":  answer(200, with(t, foundVA, "ref1", "ref2")),
		"no amount":          answer(200, with(t, foundVA, `"amount":10000`, `"amount":null`)),
		"a part of a rupiah": answer(200, with(t, foundVA, `10000`, `10000.5`)),
	} {
		c, _ := server(t, handle)
		c.findTimeout = 200 * time.Millisecond
		start := time.Now()
		if got, err := c.Find(t.Context(), va, "ref1", ""); err == nil || time.Since(start) > 3*time.Second {
			t.Errorf("E33 %s: got %v, %v after %s", name, got, err, time.Since(start))
		}
	}
}

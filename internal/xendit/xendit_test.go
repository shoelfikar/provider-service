package xendit

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// The IDs such as E13 are the rows of docs/FAILURES.md in payment-platform.

const (
	// Answers of the sandbox, without the fields that we do not read.
	created = `{"payment_request_id":"pr-1","reference_id":"ref1","status":"REQUIRES_ACTION","request_amount":10000,
		"channel_properties":{"expires_at":"2026-12-29T09:10:52.634884Z"},
		"actions":[{"type":"PRESENT_TO_CUSTOMER","descriptor":"QR_STRING","value":"some-random-qr-string"}]}`
	listed = `{"id":"pr-1","amount":10000,"reference_id":"ref1","status":"PENDING","actions":[],"failure_code":null,
		"updated":"2026-12-28T09:10:52.703Z","payment_method":{"type":"QR_CODE","ewallet":null,"status":"ACTIVE","updated":"2026-12-28T09:10:58.055Z","qr_code":{"amount":10000,
		"channel_properties":{"qr_string":"some-random-qr-string","expires_at":"2026-12-29T09:10:52.634884Z"}}}}`
	createdVA = `{"payment_request_id":"pr-1","reference_id":"ref1","status":"REQUIRES_ACTION","request_amount":10000,
		"channel_code":"BCA_VIRTUAL_ACCOUNT","channel_properties":{"display_name":"Some One","expires_at":"2026-12-29T09:10:52.634884Z"},
		"actions":[{"type":"PRESENT_TO_CUSTOMER","descriptor":"VIRTUAL_ACCOUNT_NUMBER","value":"381659999781254"}]}`
	listedVA = `{"id":"pr-1","amount":10000,"reference_id":"ref1","status":"PENDING","actions":[],"failure_code":null,
		"payment_method":{"type":"VIRTUAL_ACCOUNT","ewallet":null,"status":"ACTIVE","qr_code":null,"virtual_account":{"amount":10000,"channel_code":"BCA",
		"channel_properties":{"customer_name":"Some One","virtual_account_number":"381659999781254","expires_at":"2026-12-29T09:10:52.634884Z"}}}}`
)

var (
	expires = time.Date(2026, 12, 29, 9, 10, 52, 0, time.UTC)
	request = &providerv1.CreateTransactionRequest{Method: commonv1.Method_METHOD_QRIS, ReferenceId: "ref1", ProviderKey: "key1", AmountIdr: 10000, ExpiresAt: timestamppb.New(expires)}
	pending = &providerv1.Transaction{
		ProviderTransactionId: "pr-1", Status: providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING, AmountIdr: 10000,
		Instruction: &commonv1.Instruction{Kind: &commonv1.Instruction_QrString{QrString: "some-random-qr-string"}},
		ExpiresAt:   timestamppb.New(time.Date(2026, 12, 29, 9, 10, 52, 634884000, time.UTC)),
	}
)

// va changes a QRIS request or transaction into one for a virtual account.
func va() (*providerv1.CreateTransactionRequest, *providerv1.Transaction) {
	r, t := proto.CloneOf(request), proto.CloneOf(pending)
	r.Method = commonv1.Method_METHOD_VA
	t.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_VirtualAccount{VirtualAccount: &commonv1.VirtualAccount{Bank: "BCA", Number: "381659999781254"}}}
	return r, t
}

// server counts the requests that reach it.
func server(t *testing.T, handle http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	hits := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "test-key"), hits
}

func answer(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func cut(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func TestCreate(t *testing.T) {
	c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
		key, _, _ := r.BasicAuth()
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		got, _ := json.Marshal(body)
		want := `{"channel_code":"QRIS","channel_properties":{"expires_at":"2026-12-29T09:10:52Z"},"country":"ID","currency":"IDR","reference_id":"ref1","request_amount":10000,"type":"PAY"}`
		if r.Method != "POST" || r.URL.Path != "/v3/payment_requests" || r.Header.Get("api-version") != "2024-11-11" || key != "test-key" || string(got) != want {
			t.Errorf("got %s %s with version %q: %s", r.Method, r.URL, r.Header.Get("api-version"), got)
		}
		answer(http.StatusCreated, created)(w, r)
	})
	got := c.Create(t.Context(), request)
	want := &providerv1.CreateTransactionResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Transaction: pending}
	if !proto.Equal(got, want) || hits.Load() != 1 {
		t.Errorf("got %v after %d requests", got, hits.Load())
	}
}

func TestVirtualAccount(t *testing.T) {
	request, pending := va()
	reply := createdVA
	c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			answer(http.StatusOK, `{"data":[`+listedVA+`],"has_more":false}`)(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		want := `{"channel_code":"BCA_VIRTUAL_ACCOUNT","channel_properties":{"display_name":"Payment Gateway","expires_at":"2026-12-29T09:10:52Z"},"country":"ID","currency":"IDR","reference_id":"ref1","request_amount":10000,"type":"PAY"}`
		if string(body) != want {
			t.Errorf("sent %s", body)
		}
		answer(http.StatusCreated, reply)(w, r)
	})
	if got := c.Create(t.Context(), request); got.Outcome != providerv1.Outcome_OUTCOME_CONFIRMED || !proto.Equal(got.Transaction, pending) {
		t.Errorf("create: got %v", got)
	}
	// After a lost answer, the customer must get the same number.
	if got, err := c.Find(t.Context(), request.GetMethod(), "ref1", ""); err != nil || len(got) != 1 || !proto.Equal(got[0], pending) {
		t.Errorf("search: got %v, %v", got, err)
	}
	// Without a number, only a search can tell the customer where to pay.
	for name, bad := range map[string]string{
		"no number": strings.Replace(createdVA, "381659999781254", "", 1),
		"a QR code": strings.Replace(createdVA, "VIRTUAL_ACCOUNT_NUMBER", "QR_STRING", 1),
	} {
		reply = bad
		if got := c.Create(t.Context(), request); got.Outcome != providerv1.Outcome_OUTCOME_AMBIGUOUS {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestWallets(t *testing.T) {
	const (
		web  = "https://ewallet-service-dev.xendit.co/ewallets/sandbox/checkout?token=t1"
		deep = "https://ewallet-mock-connector.xendit.co/v1/ewallet_connector/checkouts?token=t1"
		back = "https://pay.example.com/pay/ABC/kembali"
	)
	for _, tt := range []struct {
		method             commonv1.Method
		link               string
		lifetime           time.Duration
		actions, inTheList string
	}{
		{commonv1.Method_METHOD_DANA, web, 30 * time.Minute,
			`{"type":"REDIRECT_CUSTOMER","descriptor":"DEEPLINK_URL","value":"` + deep + `"},{"type":"REDIRECT_CUSTOMER","descriptor":"WEB_URL","value":"` + web + `"},{"type":"REDIRECT_CUSTOMER","descriptor":"DEEPLINK_URL","value":"` + deep + `"}`,
			`{"action":"AUTH","url":"` + web + `","url_type":"WEB","method":"GET","qr_code":null},{"action":"AUTH","url":"` + deep + `","url_type":"MOBILE","method":"GET","qr_code":null}`},
		{commonv1.Method_METHOD_SHOPEEPAY, deep, 30 * time.Minute,
			`{"type":"PRESENT_TO_CUSTOMER","descriptor":"QR_STRING","value":"test-qr-string"},{"type":"REDIRECT_CUSTOMER","descriptor":"DEEPLINK_URL","value":"` + deep + `"}`,
			`{"action":"AUTH","url":"` + deep + `","url_type":"DEEPLINK","method":"GET","qr_code":null},{"action":"PRESENT_TO_CUSTOMER","url":null,"url_type":null,"method":null,"qr_code":"test-qr-string"}`},
	} {
		channel := strings.TrimPrefix(tt.method.String(), "METHOD_")
		t.Run(channel, func(t *testing.T) {
			made := time.Now().UTC().Truncate(time.Millisecond)
			request, want := proto.CloneOf(request), proto.CloneOf(pending)
			request.Method, request.ReturnUrl = tt.method, back
			want.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: tt.link}}
			want.ExpiresAt = timestamppb.New(made.Add(tt.lifetime))
			reply := func(actions string) string {
				return `{"payment_request_id":"pr-1","reference_id":"ref1","status":"REQUIRES_ACTION","request_amount":10000,"created":"` + made.Format(time.RFC3339Nano) + `",
					"channel_properties":{"success_return_url":"` + back + `"},"actions":[` + actions + `]}`
			}
			list := func(status string, created time.Time) string {
				return `{"data":[{"id":"pr-1","amount":10000,"reference_id":"ref1","status":"` + status + `","failure_code":null,"created":"` + created.Format(time.RFC3339Nano) + `",
					"actions":[` + tt.inTheList + `],"payment_method":{"type":"EWALLET","qr_code":null,"virtual_account":null}}],"has_more":false}`
			}
			created, listed := reply(tt.actions), list("REQUIRES_ACTION", made)
			c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					answer(http.StatusOK, listed)(w, r)
					return
				}
				body, _ := io.ReadAll(r.Body)
				if string(body) != `{"channel_code":"`+channel+`","channel_properties":{"failure_return_url":"`+back+`","success_return_url":"`+back+`"},"country":"ID","currency":"IDR","reference_id":"ref1","request_amount":10000,"type":"PAY"}` {
					t.Errorf("sent %s", body)
				}
				answer(http.StatusCreated, created)(w, r)
			})
			if got := c.Create(t.Context(), request); got.Outcome != providerv1.Outcome_OUTCOME_CONFIRMED || !proto.Equal(got.Transaction, want) {
				t.Errorf("create: got %v, want %v", got, want)
			}
			// After a lost answer, the customer must get the same link.
			if got, err := c.Find(t.Context(), tt.method, "ref1", ""); err != nil || len(got) != 1 || !proto.Equal(got[0], want) {
				t.Errorf("search: got %v, %v, want %v", got, err, want)
			}
			// Xendit gives the same status to a payment that failed and to a link
			// that nobody used.
			for status, created := range map[providerv1.TransactionStatus]time.Time{
				providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED:  made.Add(time.Minute - tt.lifetime),
				providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED: made.Add(-time.Minute - tt.lifetime),
			} {
				listed = list("FAILED", created)
				if got, err := c.Find(t.Context(), tt.method, "ref1", ""); err != nil || len(got) != 1 || got[0].Status != status {
					t.Errorf("got %v, %v, want %s", got, err, status)
				}
			}
			// The page would follow any of these.
			for name, bad := range map[string]string{
				"no link":     "",
				"a script":    `{"type":"REDIRECT_CUSTOMER","descriptor":"WEB_URL","value":"javascript:alert(1)"}`,
				"not HTTPS":   `{"type":"REDIRECT_CUSTOMER","descriptor":"WEB_URL","value":"http://example.com"}`,
				"only the QR": `{"type":"PRESENT_TO_CUSTOMER","descriptor":"QR_STRING","value":"https://example.com"}`,
			} {
				created = reply(bad)
				if got := c.Create(t.Context(), request); got.Outcome != providerv1.Outcome_OUTCOME_AMBIGUOUS {
					t.Errorf("%s: got %v", name, got)
				}
			}
		})
	}
}

func TestOVO(t *testing.T) {
	made := time.Now().UTC().Truncate(time.Millisecond)
	request, want := proto.CloneOf(request), proto.CloneOf(pending)
	request.Method, request.CustomerPhone, request.ReturnUrl = commonv1.Method_METHOD_OVO, "+6281234567890", "https://pay.example.com/pay/ABC/kembali"
	want.Instruction, want.ExpiresAt = nil, timestamppb.New(made.Add(15*time.Minute))
	list := func(status, failure string, created time.Time) string {
		return `{"data":[{"id":"pr-1","amount":10000,"reference_id":"ref1","status":"` + status + `","failure_code":` + failure + `,"created":"` + created.Format(time.RFC3339Nano) + `",
			"actions":[],"payment_method":{"type":"EWALLET","qr_code":null,"virtual_account":null,"ewallet":{"channel_code":"OVO"}}}],"has_more":false}`
	}
	listed := list("REQUIRES_ACTION", "null", made)
	c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			answer(http.StatusOK, listed)(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"channel_code":"OVO","channel_properties":{"account_mobile_number":"+6281234567890"},"country":"ID","currency":"IDR","reference_id":"ref1","request_amount":10000,"type":"PAY"}` {
			t.Errorf("sent %s", body)
		}
		answer(http.StatusCreated, `{"payment_request_id":"pr-1","reference_id":"ref1","status":"REQUIRES_ACTION","request_amount":10000,"created":"`+made.Format(time.RFC3339Nano)+`",
			"channel_properties":{"account_mobile_number":"+6281234567890"},"actions":[]}`)(w, r)
	})
	if got := c.Create(t.Context(), request); got.Outcome != providerv1.Outcome_OUTCOME_CONFIRMED || !proto.Equal(got.Transaction, want) {
		t.Errorf("create: got %v, want %v", got, want)
	}
	if got, err := c.Find(t.Context(), request.Method, "ref1", ""); err != nil || len(got) != 1 || !proto.Equal(got[0], want) {
		t.Errorf("search: got %v, %v, want %v", got, err, want)
	}
	// Both unlock the payment, so neither may come from an answer that is unclear.
	for _, tt := range []struct {
		status, failure string
		age             time.Duration
		want            providerv1.TransactionStatus
	}{
		{"FAILED", `"USER_DECLINED_PAYMENT"`, time.Minute, providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED},
		{"FAILED", "null", 16 * time.Minute, providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED},
		{"REQUIRES_ACTION", "null", 16 * time.Minute, providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING},
		{"NEW", "null", time.Minute, providerv1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED},
	} {
		listed = list(tt.status, tt.failure, made.Add(-tt.age))
		if got, err := c.Find(t.Context(), request.Method, "ref1", ""); err != nil || len(got) != 1 || got[0].Status != tt.want {
			t.Errorf("%s with %s: got %v, %v", tt.status, tt.failure, got, err)
		}
	}
}

func TestCreateFailures(t *testing.T) {
	const (
		notSent   = providerv1.Outcome_OUTCOME_NOT_SENT
		rejected  = providerv1.Outcome_OUTCOME_REJECTED
		ambiguous = providerv1.Outcome_OUTCOME_AMBIGUOUS
	)
	change := func(old, new string) http.HandlerFunc {
		if !strings.Contains(created, old) {
			t.Fatalf("no %s in the answer", old)
		}
		return answer(http.StatusCreated, strings.Replace(created, old, new, 1))
	}
	for _, tt := range []struct {
		name   string
		handle http.HandlerFunc
		want   providerv1.Outcome
		code   string
	}{
		{"E13 timeout", func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}, ambiguous, ""},
		{"E14 connection lost", cut, ambiguous, ""},
		{"E14 connection lost inside the answer", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			answer(http.StatusCreated, created)(w, r)
		}, ambiguous, ""},
		{"E15 500", answer(500, `{"error_code":"SERVER_ERROR"}`), ambiguous, "SERVER_ERROR"},
		{"E15 503", answer(503, `{"error_code":"CHANNEL_UNAVAILABLE"}`), ambiguous, "CHANNEL_UNAVAILABLE"},
		{"E15 502 in HTML", answer(502, `<html>`), ambiguous, "HTTP 502"},
		{"E16 not JSON", answer(201, `{"payment_request_id":"pr-1`), ambiguous, ""},
		{"E16 no ID", change(`"pr-1"`, `""`), ambiguous, ""},
		{"E16 no QR", change("QR_STRING", "OTHER"), ambiguous, ""},
		{"E16 another reference", change("ref1", "ref2"), ambiguous, ""},
		{"E16 unknown status", change("REQUIRES_ACTION", "NEW"), ambiguous, ""},
		{"E17 400", answer(400, `{"error_code":"API_VALIDATION_ERROR"}`), rejected, "API_VALIDATION_ERROR"},
		{"E17 403", answer(403, `{"error_code":"ACCOUNT_ACCESS_BLOCKED"}`), rejected, "ACCOUNT_ACCESS_BLOCKED"},
		{"E18 401", answer(401, `{"error_code":"INVALID_API_KEY"}`), rejected, "INVALID_API_KEY"},
		{"E19 429", answer(429, ``), rejected, "HTTP 429"},
		{"E20 408", answer(408, ``), ambiguous, "HTTP 408"},
		{"E20 409", answer(409, `{"error_code":"DUPLICATE_ERROR"}`), ambiguous, "DUPLICATE_ERROR"},
		{"not in the table", answer(404, ``), ambiguous, "HTTP 404"},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}, ambiguous, "HTTP 302"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					answer(200, `{"data":[],"has_more":false}`)(w, r)
					return
				}
				tt.handle(w, r)
			})
			c.createTimeout = 200 * time.Millisecond
			// net/http repeats some requests, but only on a connection that it has
			// used before.
			if _, err := c.Find(t.Context(), request.GetMethod(), "ref1", ""); err != nil {
				t.Fatal(err)
			}
			got := c.Create(t.Context(), request)
			if got.Outcome != tt.want || got.ProviderCode != tt.code || got.Transaction != nil {
				t.Errorf("got %v", got)
			}
			if n := hits.Load() - 1; n != 1 {
				t.Errorf("sent %d creates", n)
			}
		})
	}

	closed := httptest.NewServer(nil)
	closed.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(cut)) // nobody trusts its certificate
	defer secure.Close()
	for name, address := range map[string]string{
		"E10 no DNS": "http://xendit.invalid", "E10 refused": closed.URL, "E10 TLS": secure.URL,
	} {
		t.Run(name, func(t *testing.T) {
			if got := New(address, "test-key").Create(t.Context(), request); got.Outcome != notSent {
				t.Errorf("got %v", got)
			}
		})
	}
}

func TestFind(t *testing.T) {
	const (
		paid    = providerv1.TransactionStatus_TRANSACTION_STATUS_PAID
		expired = providerv1.TransactionStatus_TRANSACTION_STATUS_EXPIRED
		failed  = providerv1.TransactionStatus_TRANSACTION_STATUS_FAILED
		waiting = providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING
		unknown = providerv1.TransactionStatus_TRANSACTION_STATUS_UNSPECIFIED
	)
	list := func(items ...string) string { return `{"data":[` + strings.Join(items, ",") + `],"has_more":false}` }
	with := func(status, failure string) string {
		return strings.NewReplacer(`"status":"PENDING"`, `"status":"`+status+`"`, `"failure_code":null`, `"failure_code":`+failure).Replace(listed)
	}
	for _, tt := range []struct {
		name, body string
		want       []providerv1.TransactionStatus
	}{
		{"E30 nothing", list(), nil},
		{"unpaid", list(listed), []providerv1.TransactionStatus{waiting}},
		{"unpaid e-wallet status", list(with("REQUIRES_ACTION", "null")), []providerv1.TransactionStatus{waiting}},
		{"accepting payments", list(with("ACCEPTING_PAYMENTS", "null")), []providerv1.TransactionStatus{waiting}},
		{"paid", list(with("SUCCEEDED", "null")), []providerv1.TransactionStatus{paid}},
		{"expired in the old list", list(with("FAILED", `"PAYMENT_METHOD_EXPIRED"`)), []providerv1.TransactionStatus{expired}},
		{"expired in v3", list(with("EXPIRED", "null")), []providerv1.TransactionStatus{expired}},
		{"failed", list(with("FAILED", `"CHANNEL_UNAVAILABLE"`)), []providerv1.TransactionStatus{failed}},
		{"canceled", list(with("CANCELED", "null")), []providerv1.TransactionStatus{failed}},
		{"E37 two", list(listed, with("SUCCEEDED", "null")), []providerv1.TransactionStatus{waiting, paid}},
		{"E38 unknown", list(with("NEW", "null")), []providerv1.TransactionStatus{unknown}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
				if key, _, _ := r.BasicAuth(); r.Method != "GET" || r.URL.String() != "/payment_requests?reference_id=ref1" || key != "test-key" {
					t.Errorf("got %s %s", r.Method, r.URL)
				}
				answer(200, tt.body)(w, r)
			})
			got, err := c.Find(t.Context(), request.GetMethod(), "ref1", "")
			if err != nil || len(got) != len(tt.want) {
				t.Fatalf("got %v, %v", got, err)
			}
			for i, status := range tt.want {
				want := proto.CloneOf(pending)
				want.Status = status
				if status == paid {
					want.PaidAt = timestamppb.New(time.Date(2026, 12, 28, 9, 10, 58, 55e6, time.UTC))
				}
				if !proto.Equal(got[i], want) {
					t.Errorf("got %v, want %v", got[i], want)
				}
			}
		})
	}

	c, _ := server(t, answer(200, list(strings.Replace(with("SUCCEEDED", "null"), `"updated":"2026-12-28T09:10:58.055Z",`, "", 1))))
	if got, err := c.Find(t.Context(), request.GetMethod(), "ref1", ""); err != nil || len(got) != 1 || got[0].GetPaidAt() != nil {
		t.Errorf("without the time of the payment: got %v, %v", got, err)
	}

	// None of these may look like an empty list, because that ends an attempt.
	for name, handle := range map[string]http.HandlerFunc{
		"timeout":           func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"connection lost":   cut,
		"429":               answer(429, list()),
		"500":               answer(500, list()),
		"404":               answer(404, list()),
		"not JSON":          answer(200, `<html>`),
		"no list":           answer(200, `{}`),
		"null list":         answer(200, `{"data":null}`),
		"more pages":        answer(200, `{"data":[],"has_more":true}`),
		"another reference": answer(200, list(strings.Replace(listed, "ref1", "ref2", 1))),
		"no ID":             answer(200, list(strings.Replace(listed, "pr-1", "", 1))),
	} {
		t.Run("E33 "+name, func(t *testing.T) {
			c, _ := server(t, handle)
			c.findTimeout = 200 * time.Millisecond
			if got, err := c.Find(t.Context(), request.GetMethod(), "ref1", ""); err == nil {
				t.Errorf("got %v without an error", got)
			}
		})
	}
}

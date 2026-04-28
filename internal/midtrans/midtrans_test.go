package midtrans

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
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
	// Answers of the sandbox, without the fields that we do not read. Those for
	// OVO and ShopeePay are from the docs, because our account cannot make one.
	created = `{"status_code":"201","status_message":"Success, Bank Transfer transaction is created","transaction_id":"tx-1","order_id":"ref1",
		"gross_amount":"10000.00","currency":"IDR","payment_type":"bank_transfer","transaction_time":"2026-12-27 15:47:01","transaction_status":"pending",
		"va_numbers":[{"bank":"bca","va_number":"51791826801297381755084"}],"expiry_time":"2026-12-28 15:47:00"}`
	createdQRIS = `{"status_code":"201","status_message":"Qris transaction is created","transaction_id":"tx-1","order_id":"ref1",
		"gross_amount":"10000.00","currency":"IDR","payment_type":"qris","transaction_time":"2026-12-27 15:47:01","transaction_status":"pending",
		"acquirer":"gopay","qr_string":"some-qr-string","expiry_time":"2026-12-28 15:47:00"}`
	foundQRIS = `{"status_code":"201","status_message":"Success, transaction is found","transaction_id":"tx-1","order_id":"ref1",
		"gross_amount":"10000.00","currency":"IDR","payment_type":"qris","transaction_time":"2026-12-27 15:47:01","transaction_status":"pending",
		"expiry_time":"2026-12-28 15:47:00"}`
	createdOVO = `{"status_code":"201","status_message":"Ovo transaction is created","transaction_id":"tx-1","order_id":"ref1",
		"gross_amount":"10000.00","currency":"IDR","payment_type":"ovo","transaction_time":"2026-12-28 15:45:55","transaction_status":"pending",
		"fraud_status":"accept","expiry_time":"2026-12-28 15:47:00","payer_phone_number":"081200000001"}`
	createdShopeePay = `{"status_code":"201","status_message":"ShopeePay transaction is created","channel_response_code":"0","transaction_id":"tx-1","order_id":"ref1",
		"gross_amount":"10000.00","currency":"IDR","payment_type":"shopeepay","transaction_time":"2026-12-27 15:47:01","transaction_status":"pending",
		"actions":[{"name":"deeplink-redirect","method":"GET","url":"https://wallet.example/pay?token=1"}]}`
	nothing = `{"status_code":"404","status_message":"Transaction doesn't exist.","id":"a5fd7c77"}`

	notSent   = providerv1.Outcome_OUTCOME_NOT_SENT
	confirmed = providerv1.Outcome_OUTCOME_CONFIRMED
	rejected  = providerv1.Outcome_OUTCOME_REJECTED
	ambiguous = providerv1.Outcome_OUTCOME_AMBIGUOUS
	qris      = commonv1.Method_METHOD_QRIS
	va        = commonv1.Method_METHOD_VA
	ovo       = commonv1.Method_METHOD_OVO
	dana      = commonv1.Method_METHOD_DANA
	shopeepay = commonv1.Method_METHOD_SHOPEEPAY
)

var pending = &providerv1.Transaction{
	ProviderTransactionId: "tx-1", Status: providerv1.TransactionStatus_TRANSACTION_STATUS_PENDING, AmountIdr: 10000,
	Instruction: &commonv1.Instruction{Kind: &commonv1.Instruction_VirtualAccount{VirtualAccount: &commonv1.VirtualAccount{Bank: "BCA", Number: "51791826801297381755084"}}},
	// 15:47:00 in Jakarta.
	ExpiresAt: timestamppb.New(time.Date(2026, 12, 28, 8, 47, 0, 0, time.UTC)),
}

func request(m commonv1.Method) *providerv1.CreateTransactionRequest {
	return &providerv1.CreateTransactionRequest{Method: m, ReferenceId: "ref1", ProviderKey: "key1", AmountIdr: 10000, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
		CustomerPhone: "+6281200000001", ReturnUrl: "https://pay.example/kembali"}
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
	return New(srv.URL, "test-key", nil), hits
}

func answer(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func cut(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func TestCreate(t *testing.T) {
	code := proto.CloneOf(pending)
	code.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_QrString{QrString: "some-qr-string"}}
	// The page needs nothing for OVO. ShopeePay does not tell when its link ends.
	phone, wallet := proto.CloneOf(pending), proto.CloneOf(pending)
	phone.Instruction, wallet.ExpiresAt = nil, nil
	wallet.Instruction = &commonv1.Instruction{Kind: &commonv1.Instruction_RedirectUrl{RedirectUrl: "https://wallet.example/pay?token=1"}}
	for _, tt := range []struct {
		method       commonv1.Method
		answer, kind string
		// options is the object that only this method has.
		field   string
		options map[string]string
		want    *providerv1.Transaction
	}{
		{va, created, "bank_transfer", "bank_transfer", map[string]string{"bank": "bca"}, pending},
		{qris, createdQRIS, "qris", "", nil, code},
		{ovo, createdOVO, "ovo", "ovo", map[string]string{"payer_phone_number": "081200000001"}, phone},
		{shopeepay, createdShopeePay, "shopeepay", "shopeepay", map[string]string{"callback_url": "https://pay.example/kembali"}, wallet},
	} {
		c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Type   string `json:"payment_type"`
				Detail struct {
					ID     string `json:"order_id"`
					Amount int64  `json:"gross_amount"`
				} `json:"transaction_details"`
				Expiry *struct {
					Duration int64 `json:"expiry_duration"`
					Unit     string
				} `json:"custom_expiry"`
			}
			body, _ := io.ReadAll(r.Body)
			err := json.Unmarshal(body, &in)
			var fields map[string]json.RawMessage
			json.Unmarshal(body, &fields)
			var options map[string]string
			json.Unmarshal(fields[tt.field], &options)
			key, _, _ := r.BasicAuth()
			if err != nil || r.Method != "POST" || r.URL.Path != "/v2/charge" || key != "test-key" || r.Header.Get("Idempotency-Key") != "key1" {
				t.Errorf("got %s %s with %v, %v", r.Method, r.URL, r.Header, err)
			}
			if in.Type != tt.kind || !maps.Equal(options, tt.options) || in.Detail.ID != "ref1" || in.Detail.Amount != 10000 {
				t.Errorf("got %+v", in)
			}
			if tt.method == ovo {
				if in.Expiry != nil {
					t.Error("OVO has its own time")
				}
			} else if in.Expiry == nil {
				t.Errorf("%s: no expiry", tt.method)
				// Never later than what we tell the customer.
			} else if in.Expiry.Unit != "second" || in.Expiry.Duration > 3600 || in.Expiry.Duration < 3590 {
				t.Errorf("expiry %+v", in.Expiry)
			}
			answer(200, tt.answer)(w, r)
		})
		if got := c.Create(t.Context(), request(tt.method)); got.Outcome != confirmed || !proto.Equal(got.Transaction, tt.want) {
			t.Errorf("%s: got %v", tt.method, got)
		}
	}
}

func TestCreateFailures(t *testing.T) {
	change := func(old, new string) http.HandlerFunc {
		if !strings.Contains(created, old) {
			t.Fatalf("no %s in the answer", old)
		}
		return answer(200, strings.Replace(created, old, new, 1))
	}
	refuse := func(code string) http.HandlerFunc {
		return answer(200, `{"status_code":"`+code+`","status_message":"No.","id":"7a40ffd7"}`)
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
			answer(200, created)(w, r)
		}, ambiguous, ""},
		{"E15 500", refuse("500"), ambiguous, "500"},
		{"E15 HTTP 503", answer(503, `{"status_code":"503"}`), ambiguous, "503"},
		{"E15 502 in HTML", answer(502, `<html>`), ambiguous, "HTTP 502"},
		// The body must not turn an error of the gateway into a refusal.
		{"E15 500 with another code", answer(500, `{"status_code":"402"}`), ambiguous, "402"},
		{"E16 not JSON", answer(200, `{"status_code":"201`), ambiguous, "HTTP 200"},
		{"E16 no code", answer(200, `{}`), ambiguous, "HTTP 200"},
		{"E16 no ID", change(`"tx-1"`, `""`), ambiguous, "201"},
		{"E16 no number", change(`"51791826801297381755084"`, `""`), ambiguous, "201"},
		{"E16 another reference", change("ref1", "ref2"), ambiguous, "201"},
		{"E16 unknown status", change("pending", "new"), ambiguous, "201"},
		{"E16 no amount", change("10000.00", ""), ambiguous, "201"},
		{"E16 a part of a rupiah", change("10000.00", "10000.50"), ambiguous, "201"},
		{"E17 400", answer(400, `{"status_code":"400","validation_messages":["payment_type is not supported: dana"]}`), rejected, "400"},
		{"E17 400 in the body", refuse("400"), rejected, "400"},
		{"E17 402 not activated", refuse("402"), rejected, "402"},
		{"E17 403", refuse("403"), rejected, "403"},
		{"E18 401", answer(401, `{"status_code":"401"}`), rejected, "401"},
		{"E18 401 in the body", refuse("401"), rejected, "401"},
		{"E19 429", answer(429, ``), rejected, "HTTP 429"},
		{"E20 408", answer(408, ``), ambiguous, "HTTP 408"},
		{"E20 409", refuse("409"), ambiguous, "409"},
		{"E21 406 the reference has a payment", refuse("406"), ambiguous, "406"},
		{"E22 202 the key is in use", answer(202, `{"id":"dde87a32","status_message":"Received multiple request with the same idempotency key"}`), ambiguous, "HTTP 202"},
		{"202 in the body", refuse("202"), ambiguous, "202"},
		{"202 with a payment", change(`"201"`, `"202"`), ambiguous, "202"},
		{"not in the table", refuse("404"), ambiguous, "404"},
		{"redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, ambiguous, "HTTP 302"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					answer(200, nothing)(w, r)
					return
				}
				tt.handle(w, r)
			})
			c.createTimeout = 200 * time.Millisecond
			// net/http repeats some requests, but only on a connection that it has
			// used before.
			if _, err := c.Find(t.Context(), va, "ref1", ""); err != nil {
				t.Fatal(err)
			}
			got := c.Create(t.Context(), request(va))
			if got.Outcome != tt.want || got.ProviderCode != tt.code || got.Transaction != nil {
				t.Errorf("got %v", got)
			}
			if n := hits.Load() - 1; n != 1 {
				t.Errorf("sent %d creates", n)
			}
		})
	}

	// Without its code, the customer cannot pay a QRIS payment.
	c, _ := server(t, answer(200, strings.Replace(createdQRIS, "some-qr-string", "", 1)))
	if got := c.Create(t.Context(), request(qris)); got.Outcome != ambiguous {
		t.Errorf("QRIS without a code: got %v", got)
	}
	for name, body := range map[string]string{
		"without a link":  strings.Replace(createdShopeePay, "deeplink-redirect", "other", 1),
		"with a bad link": strings.Replace(createdShopeePay, "https://wallet", "javascript://wallet", 1),
	} {
		c, _ := server(t, answer(200, body))
		if got := c.Create(t.Context(), request(shopeepay)); got.Outcome != ambiguous {
			t.Errorf("ShopeePay %s: got %v", name, got)
		}
	}
	// Midtrans has no payment then, so the OVO lock may end at once.
	c, _ = server(t, answer(200, `{"status_code":"404","status_message":"User with requested phone number doesn't exist","id":"781ea7c4"}`))
	if got := c.Create(t.Context(), request(ovo)); got.Outcome != rejected || got.ProviderCode != "404" {
		t.Errorf("OVO without an account: got %v", got)
	}
	c, _ = server(t, answer(404, `<html>`))
	if got := c.Create(t.Context(), request(ovo)); got.Outcome != ambiguous {
		t.Errorf("OVO with a 404 of something else: got %v", got)
	}
	closed := httptest.NewServer(nil)
	closed.Close()
	if got := New(closed.URL, "test-key", nil).Create(t.Context(), request(va)); got.Outcome != notSent {
		t.Errorf("E10: got %v", got)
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
	// with is what the sandbox answers later. An expired payment has code 407.
	with := func(code, status string) string {
		return strings.NewReplacer(`"201"`, `"`+code+`"`, `"pending"`, `"`+status+`"`).Replace(created)
	}
	for _, tt := range []struct {
		name, body string
		want       providerv1.TransactionStatus
		paidAt     *timestamppb.Timestamp
	}{
		{"unpaid", created, waiting, nil},
		{"paid", strings.Replace(with("200", "settlement"), `"expiry_time"`, `"settlement_time":"2026-12-27 15:47:02","expiry_time"`, 1), paid, timestamppb.New(time.Date(2026, 12, 27, 8, 47, 2, 0, time.UTC))},
		{"paid without a time", with("200", "settlement"), paid, nil},
		{"captured", with("200", "capture"), paid, nil},
		{"refunded", with("200", "refund"), paid, nil},
		{"partly refunded", with("200", "partial_refund"), paid, nil},
		{"expired", with("407", "expire"), expired, nil},
		{"canceled", with("200", "cancel"), failed, nil},
		{"denied", with("202", "deny"), failed, nil},
		{"failed", with("200", "failure"), failed, nil},
		{"E38 unknown", with("200", "new"), unknown, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
				if key, _, _ := r.BasicAuth(); r.Method != "GET" || r.URL.String() != "/v2/ref1/status" || key != "test-key" {
					t.Errorf("got %s %s", r.Method, r.URL)
				}
				answer(200, tt.body)(w, r)
			})
			want := proto.CloneOf(pending)
			want.Status, want.PaidAt = tt.want, tt.paidAt
			if got, err := c.Find(t.Context(), va, "ref1", ""); err != nil || len(got) != 1 || !proto.Equal(got[0], want) {
				t.Errorf("got %v, %v, want %v", got, err, want)
			}
		})
	}

	c, _ := server(t, answer(200, foundQRIS))
	if got, err := c.Find(t.Context(), qris, "ref1", ""); err != nil || len(got) != 1 || got[0].Status != waiting || got[0].Instruction != nil {
		t.Errorf("E35 QRIS without its code: got %v, %v", got, err)
	}
	// The docs write this status in capitals. https://docs.midtrans.com/reference/get-transaction-status
	c, _ = server(t, answer(200, strings.NewReplacer(`"201"`, `"200"`, `"pending"`, `"PENDING"`).Replace(createdShopeePay)))
	if got, err := c.Find(t.Context(), shopeepay, "ref1", ""); err != nil || len(got) != 1 || got[0].Status != waiting || got[0].GetInstruction().GetRedirectUrl() == "" {
		t.Errorf("unpaid ShopeePay with its link: got %v, %v", got, err)
	}
	for _, code := range []int{200, 404} {
		c, _ := server(t, answer(code, nothing))
		if got, err := c.Find(t.Context(), va, "ref1", ""); err != nil || len(got) != 0 {
			t.Errorf("E30 nothing with HTTP %d: got %v, %v", code, got, err)
		}
	}

	t.Run("E37 another payment of the reference", func(t *testing.T) {
		second := strings.Replace(with("200", "settlement"), "tx-1", "tx-2", 1)
		for name, tt := range map[string]struct {
			id, answer string
			want       []string // nil for an error
			searches   int32
		}{
			"known":                   {"tx-1", second, []string{"tx-1"}, 1},
			"other":                   {"tx-2", second, []string{"tx-1", "tx-2"}, 2},
			"made up":                 {"tx-3", nothing, []string{"tx-1"}, 2},
			"of another reference":    {"tx-2", strings.Replace(second, "ref1", "ref2", 1), nil, 2},
			"the second search fails": {"tx-2", `{"status_code":"500"}`, nil, 2},
		} {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/ref1/status" {
					answer(200, created)(w, r)
					return
				}
				if r.URL.Path != "/v2/"+tt.id+"/status" {
					t.Errorf("%s: got %s", name, r.URL)
				}
				answer(200, tt.answer)(w, r)
			})
			var ids []string
			got, err := c.Find(t.Context(), va, "ref1", tt.id)
			for _, g := range got {
				ids = append(ids, g.GetProviderTransactionId())
			}
			if (err != nil) != (tt.want == nil) || !slices.Equal(ids, tt.want) || hits.Load() != tt.searches {
				t.Errorf("%s: got %v, %v after %d searches", name, ids, err, hits.Load())
			}
		}
	})

	// None of these may look like an empty list, because that ends an attempt.
	for name, handle := range map[string]http.HandlerFunc{
		"timeout":           func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"connection lost":   cut,
		"401":               answer(200, `{"status_code":"401"}`),
		"429":               answer(429, ``),
		"500":               answer(500, nothing),
		"404 in HTML":       answer(404, `<html>`),
		"no code":           answer(200, `{}`),
		"no ID":             answer(200, strings.Replace(created, "tx-1", "", 1)),
		"another reference": answer(200, strings.Replace(created, "ref1", "ref2", 1)),
		"no amount":         answer(200, strings.Replace(created, "10000.00", "", 1)),
	} {
		t.Run("E33 "+name, func(t *testing.T) {
			c, _ := server(t, handle)
			c.findTimeout = 200 * time.Millisecond
			if got, err := c.Find(t.Context(), va, "ref1", ""); err == nil {
				t.Errorf("got %v without an error", got)
			}
		})
	}
}

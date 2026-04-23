package doku

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// Answers of the sandbox, without the fields that we do not read.
const (
	paidOVO = `{"order":{"invoice_number":"ref1","amount":10000},"ovo_payment":{"date":"20261227203605","trace_number":642208,"response_code":"00",
		"cash_used":10000,"status":"SUCCESS"}}`
	foundOVO = `{"order":{"invoice_number":"ref1","amount":10000},"transaction":{"status":"SUCCESS","date":"2026-12-27T13:36:05Z","original_request_id":"642208"},
		"channel":{"id":"EMONEY_OVO"},"ovo_payment":{"date":"20261227203605","response_code":"00","status":"SUCCESS"}}`

	ovo = commonv1.Method_METHOD_OVO
)

// ovoServer needs no signature in a header, as DOKU does for this path only.
func ovoServer(t *testing.T, handle http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()
	hits := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return client(t, srv.URL), hits
}

func ovoRequest() *providerv1.CreateTransactionRequest {
	r := request(ovo)
	r.CustomerPhone = "+6281211111111"
	return r
}

// ovoResults is how each answer of OVO must be read, both for a create and for a
// search.
var ovoResults = []struct {
	status, code string
	want         providerv1.TransactionStatus
}{
	{"SUCCESS", "00", paid},
	{"FAILED", "13", failure}, {"FAILED", "14", failure}, {"FAILED", "17", failure}, {"FAILED", "56", failure}, {"FAILED", "58", failure},
	{"FAILED", "61", failure}, {"FAILED", "63", failure}, {"FAILED", "64", failure}, {"FAILED", "65", failure}, {"FAILED", "67", failure},
	// The customer may have paid these (E28, E55).
	{"FAILED", "68", strange}, {"TIMEOUT", "", strange}, {"TIMEOUT", "14", strange}, {"FAILED", "", strange}, {"FAILED", "ER", strange},
	{"FAILED", "40", strange}, {"FAILED", "94", strange}, {"FAILED", "00", strange}, {"SUCCESS", "14", strange}, {"SUCCESS", "68", strange}, {"", "", strange},
}

func ovoTransaction(s providerv1.TransactionStatus) *providerv1.Transaction {
	t := &providerv1.Transaction{ProviderTransactionId: "ref1", Status: s, AmountIdr: 10000}
	if s == paid {
		t.PaidAt = timestamppb.New(time.Date(2026, 12, 27, 13, 36, 5, 0, time.UTC))
	}
	return t
}

func TestCreateOVO(t *testing.T) {
	sum := sha256.Sum256([]byte("10000clientref1081211111111secret"))
	want := `{"client":{"id":"client"},"order":{"amount":10000,"invoice_number":"ref1"},"ovo_info":{"ovo_id":"081211111111"},"security":{"check_sum":"` + hex.EncodeToString(sum[:]) + `"}}`
	for _, tt := range ovoResults {
		c, hits := ovoServer(t, func(w http.ResponseWriter, r *http.Request) {
			if body, _ := io.ReadAll(r.Body); r.Method != "POST" || r.URL.Path != "/ovo-emoney/v1/payment" || string(body) != want || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("got %s %s with %v\n%s, want\n%s", r.Method, r.URL, r.Header, body, want)
			}
			answer(200, with(t, paidOVO, `"00"`, `"`+tt.code+`"`, "SUCCESS", tt.status))(w, r)
		})
		c.createTimeout = time.Nanosecond // only for the other methods
		got := c.Create(t.Context(), ovoRequest())
		if tt.want == strange {
			if got.Outcome != ambiguous || got.Transaction != nil {
				t.Errorf("E28 %s %s: got %v", tt.status, tt.code, got)
			}
		} else if got.Outcome != confirmed || !proto.Equal(got.Transaction, ovoTransaction(tt.want)) {
			t.Errorf("%s %s: got %v", tt.status, tt.code, got)
		}
		if hits.Load() != 1 {
			t.Errorf("sent %d requests", hits.Load())
		}
	}
	if c := client(t, ""); c.ovoTimeout != 90*time.Second {
		t.Errorf("waits %s for the customer", c.ovoTimeout)
	}
}

func TestCreateOVOFailures(t *testing.T) {
	const refusal = `{"order":{"invoice_number":"ref1","amount":10000},"error":{"message":"security.check_sum is not match"}}`
	for _, tt := range []struct {
		name   string
		handle http.HandlerFunc
		want   providerv1.Outcome
		code   string
	}{
		{"E13 timeout", hang, ambiguous, ""},
		{"E54 connection lost", cut, ambiguous, ""},
		{"E15 500", answer(500, refusal), ambiguous, "HTTP 500"},
		{"E15 500 with a payment", answer(500, paidOVO), ambiguous, "00"},
		{"E16 not JSON", answer(200, `<html>`), ambiguous, "HTTP 200"},
		{"E16 no result", answer(200, `{"order":{"invoice_number":"ref1","amount":10000}}`), ambiguous, "HTTP 200"},
		{"E16 another reference", answer(200, with(t, paidOVO, "ref1", "ref2")), ambiguous, "00"},
		{"E16 another amount", answer(200, with(t, paidOVO, "10000", "1000")), ambiguous, "00"},
		{"E17 400", answer(400, refusal), rejected, "HTTP 400"},
		{"E18 403", answer(403, refusal), rejected, "HTTP 403"},
		{"E19 429", answer(429, ``), rejected, "HTTP 429"},
		{"404", answer(404, refusal), ambiguous, "HTTP 404"},
		{"409", answer(409, refusal), ambiguous, "HTTP 409"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := ovoServer(t, tt.handle)
			c.ovoTimeout = 200 * time.Millisecond
			if got := c.Create(t.Context(), ovoRequest()); got.Outcome != tt.want || got.ProviderCode != tt.code || got.Transaction != nil {
				t.Errorf("got %v", got)
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("sent %d creates", n)
			}
		})
	}
	closed := httptest.NewServer(nil)
	closed.Close()
	if got := client(t, closed.URL).Create(t.Context(), ovoRequest()); got.Outcome != notSent {
		t.Errorf("E10: got %v", got)
	}
}

func TestFindOVO(t *testing.T) {
	for _, tt := range ovoResults {
		// This is the trace number of OVO, and 0 or nothing if nobody paid.
		for _, id := range []string{"642208", "0", ""} {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != findOrder+"ref1" {
					t.Errorf("got %s", r.URL)
				}
				answer(200, with(t, foundOVO, "SUCCESS", tt.status, `"642208"`, `"`+id+`"`, `"00"`, `"`+tt.code+`"`, `"status":"SUCCESS"`, `"status":"`+tt.status+`"`))(w, r)
			})
			if got, err := c.Find(t.Context(), ovo, "ref1", "642208"); err != nil || len(got) != 1 || !proto.Equal(got[0], ovoTransaction(tt.want)) {
				t.Errorf("E55 %s %s: got %v, %v", tt.status, tt.code, got, err)
			}
			if hits.Load() != 1 {
				t.Errorf("sent %d requests", hits.Load())
			}
		}
	}
	// DOKU does not know the payment until the customer did something (E54).
	c, _ := server(t, answer(404, noOrder))
	if got, err := c.Find(t.Context(), ovo, "ref1", ""); err != nil || len(got) != 0 {
		t.Errorf("E54: got %v, %v", got, err)
	}
	for name, body := range map[string]string{"another reference": with(t, foundOVO, "ref1", "ref2"), "no amount": with(t, foundOVO, "10000", "null"), "empty": `{}`} {
		c, _ := server(t, answer(200, body))
		if got, err := c.Find(t.Context(), ovo, "ref1", ""); err == nil {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

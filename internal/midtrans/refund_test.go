package midtrans

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

const (
	// These are from the docs, because the sandbox has no payment that we can both
	// pay and refund.
	madeRefund = `{"status_code":"200","status_message":"Success, refund request is approved","transaction_id":"tx-1","order_id":"ref1","payment_type":"qris",
		"transaction_time":"2026-12-27 15:47:01","transaction_status":"partial_refund","gross_amount":"10000.00","refund_chargeback_id":47594,"refund_amount":"3000.00","refund_key":"r1"}`
	// DANA has its own ID as the order_id, and no ID for the refund.
	madeRefundDANA = `{"status_code":"200","status_message":"Success, refund request is approved","order_id":"A120240830074017NP16XMU4JTID","gross_amount":"3000.00",
		"payment_type":"dana","transaction_status":"refund","refund_amount":"3000.00","refund_key":"r1"}`
	deniedRefund = `{"status_code":"202","status_message":"Refund denied by the bank","transaction_id":"tx-1","order_id":"ref1","gross_amount":"10000.00",
		"transaction_status":"settlement","refund_chargeback_id":47594,"refund_amount":"0.00","refund_key":"r1"}`
	refunded = `{"status_code":"200","transaction_id":"tx-1","order_id":"ref1","gross_amount":"10000.00","transaction_status":"partial_refund","settlement_time":"2026-12-27 15:48:00",
		"refund_amount":"7000.00","refunds":[
			{"refund_chargeback_id":1,"refund_amount":"5000.00","created_at":"2026-12-28 00:14:20","reason":"some reason","refund_key":"r1","refund_method":"online","bank_confirmed_at":"2026-12-28 02:30:20"},
			{"refund_chargeback_id":2,"refund_amount":"2000.00","created_at":"2026-12-28 01:23:15","reason":"","refund_key":"r2"}]}`

	succeeded = providerv1.RefundStatus_REFUND_STATUS_SUCCEEDED
)

var refundRequest = &providerv1.CreateRefundRequest{Method: qris, ProviderPaymentId: "tx-1", ReferenceId: "r1", ProviderKey: "key1", AmountIdr: 3000}

func TestRefund(t *testing.T) {
	for body, id := range map[string]string{madeRefund: "47594", madeRefundDANA: ""} {
		c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
			var in map[string]any
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			key, _, _ := r.BasicAuth()
			if want := (map[string]any{"refund_key": "r1", "amount": 3000.0}); fmt.Sprint(in) != fmt.Sprint(want) || r.Method != "POST" || r.URL.Path != "/v2/tx-1/refund" || key != "test-key" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("got %s %s %v", r.Method, r.URL, in)
			}
			answer(200, body)(w, r)
		})
		want := &providerv1.CreateRefundResponse{Outcome: confirmed, Refund: &providerv1.Refund{ProviderRefundId: id, ReferenceId: "r1", AmountIdr: 3000, Status: succeeded}}
		if got := c.Refund(t.Context(), refundRequest); !proto.Equal(got, want) || hits.Load() != 1 {
			t.Errorf("got %v after %d requests", got, hits.Load())
		}
	}
}

func TestRefundFailures(t *testing.T) {
	change := func(body, old, new string) http.HandlerFunc {
		if !strings.Contains(body, old) {
			t.Fatalf("no %s in the answer", old)
		}
		return answer(200, strings.Replace(body, old, new, 1))
	}
	for _, tt := range []struct {
		name   string
		handle http.HandlerFunc
		want   providerv1.Outcome
		code   string
	}{
		{"E72 timeout", func(_ http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}, ambiguous, ""},
		{"E72 connection lost", cut, ambiguous, ""},
		{"E72 500", answer(500, `{"status_code":"500"}`), ambiguous, "500"},
		{"E72 500 in the body", answer(200, `{"status_code":"500"}`), ambiguous, "500"},
		{"E72 408", answer(408, ``), ambiguous, "HTTP 408"},
		{"not from midtrans", answer(404, `not found`), ambiguous, "HTTP 404"},
		{"E73 our key is there already", answer(200, `{"status_code":"406","status_message":"Duplicate refund ID"}`), ambiguous, "406"},
		// These are answers of the sandbox.
		{"no such payment", answer(200, `{"status_code":"404","status_message":"Transaction doesn't exist.","id":"655f7e3c"}`), rejected, "404"},
		{"not paid", answer(200, `{"status_code":"412","status_message":"Merchant cannot modify the status of the transaction.","id":"9c5eec93"}`), rejected, "412"},
		{"E76", answer(200, `{"status_code":"414","status_message":"Refund request is rejected due to invalid amount.","id":"8bf64f48"}`), rejected, "414"},
		{"E77", answer(200, `{"status_code":"418","status_message":"Payment Provider doesn't allow refund within this time","id":"4e1f7ee6"}`), rejected, "418"},
		{"400", answer(400, `{"status_code":"400","status_message":"One or more parameters in the payload is invalid."}`), rejected, "400"},
		{"401", answer(401, `{"error":"Unauthorized"}`), rejected, "HTTP 401"},
		{"429", answer(429, ``), rejected, "HTTP 429"},
		{"denied", answer(200, deniedRefund), rejected, "202"},
		{"another one is denied", change(deniedRefund, `"r1"`, `"r2"`), ambiguous, "202"},
		{"202 with money", change(deniedRefund, `"0.00"`, `"3000.00"`), ambiguous, "202"},
		{"not JSON", answer(200, `{"status_code":"200`), ambiguous, "HTTP 200"},
		{"another refund", change(madeRefund, `"r1"`, `"r2"`), ambiguous, "200"},
		{"the sum of two refunds", change(madeRefund, `"3000.00"`, `"5000.00"`), ambiguous, "200"},
		{"no amount", change(madeRefund, `"3000.00"`, `""`), ambiguous, "200"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					answer(200, refunded)(w, r)
					return
				}
				tt.handle(w, r)
			})
			c.createTimeout = 200 * time.Millisecond
			// net/http may repeat a request on a connection that it has used before.
			if _, _, err := c.FindRefunds(t.Context(), "tx-1", "ref1"); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			got := c.Refund(t.Context(), refundRequest)
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("it took %s", d)
			}
			if got.Outcome != tt.want || got.ProviderCode != tt.code || got.Refund != nil {
				t.Errorf("got %v", got)
			}
			if n := hits.Load() - 1; n != 1 {
				t.Errorf("sent %d refunds", n)
			}
		})
	}
	t.Run("E71 refused", func(t *testing.T) {
		closed := httptest.NewServer(nil)
		closed.Close()
		if got := New(closed.URL, "test-key", nil).Refund(t.Context(), refundRequest); got.Outcome != notSent {
			t.Errorf("got %v", got)
		}
	})
}

func TestFindRefunds(t *testing.T) {
	paid := strings.NewReplacer(`"201"`, `"200"`, "pending", "settlement").Replace(foundQRIS)
	refund := func(id, key string, amount int64, s providerv1.RefundStatus) *providerv1.Refund {
		return &providerv1.Refund{ProviderRefundId: id, ReferenceId: key, AmountIdr: amount, Status: s}
	}
	both := []*providerv1.Refund{refund("1", "r1", 5000, succeeded), refund("2", "r2", 2000, succeeded)}
	for _, tt := range []struct {
		name string
		code int
		body string
		want []*providerv1.Refund
		ok   bool
	}{
		{"none", 200, paid, nil, true},
		{"some", 200, refunded, both, true},
		{"everything", 200, strings.Replace(refunded, "partial_refund", "refund", 1), both, true},
		{"denied", 200, strings.Replace(refunded, `"5000.00"`, `"0.00"`, 1), []*providerv1.Refund{refund("1", "r1", 0, providerv1.RefundStatus_REFUND_STATUS_FAILED), both[1]}, true},
		{"made at midtrans", 200, strings.Replace(refunded, `"refund_key":"r2"`, `"refund_key":"x"`, 1), []*providerv1.Refund{both[0], refund("2", "x", 2000, succeeded)}, true},

		// None of these may look like an empty list, or the same money goes back again.
		{"E80 no payment", 200, nothing, nil, false},
		{"E80 500", 500, paid, nil, false},
		{"E80 500 in the body", 200, strings.Replace(paid, `"200"`, `"500"`, 1), nil, false},
		{"E80 401", 401, `{"error":"Unauthorized"}`, nil, false},
		{"E80 not JSON", 200, `{"status_code":"200`, nil, false},
		{"E80 not paid", 200, foundQRIS, nil, false},
		{"E80 cancelled", 200, strings.Replace(paid, "settlement", "cancel", 1), nil, false},
		{"E80 another payment", 200, strings.Replace(paid, "tx-1", "tx-2", 1), nil, false},
		{"E80 another reference", 200, strings.Replace(paid, "ref1", "ref2", 1), nil, false},
		{"E80 refunds without a list", 200, strings.Replace(paid, "settlement", "partial_refund", 1), nil, false},
		{"E80 no amount", 200, strings.Replace(refunded, `"2000.00"`, `""`, 1), nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v2/tx-1/status" {
					t.Errorf("got %s %s", r.Method, r.URL)
				}
				answer(tt.code, tt.body)(w, r)
			})
			id, found, err := c.FindRefunds(t.Context(), "tx-1", "ref1")
			if (err == nil) != tt.ok || (id == "tx-1") != tt.ok || hits.Load() != 1 {
				t.Fatalf("got %q, %v, %v after %d requests", id, found, err, hits.Load())
			}
			if !proto.Equal(&providerv1.FindRefundsResponse{Refunds: found}, &providerv1.FindRefundsResponse{Refunds: tt.want}) {
				t.Errorf("got %v", found)
			}
		})
	}

	c, _ := server(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	c.findTimeout = 100 * time.Millisecond
	start := time.Now()
	if id, _, err := c.FindRefunds(t.Context(), "tx-1", "ref1"); err == nil || id != "" || time.Since(start) > 3*time.Second {
		t.Errorf("timeout: got %q, %v after %s", id, err, time.Since(start))
	}
}

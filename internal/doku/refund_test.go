package doku

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// Answers of the sandbox, without the fields that we do not read.
const (
	// The reference of the payment is not ours here.
	refundedDANA = `{"responseCode":"2005800","responseMessage":"Successful","originalPartnerReferenceNo":"xlVhvIjiCdnaguUO","refundNo":"FK5HGNQlajtthYHQsq3",
		"partnerRefundNo":"r1","refundAmount":{"value":"3000.00","currency":"IDR"},"refundTime":"2026-12-27T20:11:12+07:00"}`
	refundedShopeePay = `{"responseCode":"2005800","responseMessage":"Successful","refundNo":"503988464067955994","partnerRefundNo":"r1",
		"refundAmount":{"value":"3000.00","currency":"IDR"},"refundTime":"2026-12-27T20:15:15+07:00",
		"additionalInfo":{"transactionType":15,"createTime":"2026-12-27T20:15:15+07:00","latestTransactionStatus":"00"}}`
	refunded = `{"responseCode":"2005500","responseMessage":"Successful","originalPartnerReferenceNo":"ref1","originalExternalId":"key1","serviceCode":"55",
		"latestTransactionStatus":"04","transactionStatusDesc":"REFUNDED","paidTime":"2026-12-27T20:11:10+07:00","transAmount":{"value":"10000.00","currency":"IDR"},
		"refundHistory":[
			{"refundNo":"d1","partnerReferenceNo":"ref1","refundAmount":{"value":"5000.00","currency":"IDR"},"refundStatus":"00","refundDate":"2026-12-27T20:11:12+07:00","partnerRefundNo":"r1"},
			{"refundNo":"d2","partnerReferenceNo":"ref1","refundAmount":{"value":"2000.00","currency":"IDR"},"refundStatus":"00","refundDate":"2026-12-27T20:11:14+07:00","partnerRefundNo":"r2"}]}`

	refundPath = "/direct-debit/core/v1/debit/refund"

	succeeded     = providerv1.RefundStatus_REFUND_STATUS_SUCCEEDED
	refundPending = providerv1.RefundStatus_REFUND_STATUS_PENDING
	refundFailure = providerv1.RefundStatus_REFUND_STATUS_FAILED
	refundStrange = providerv1.RefundStatus_REFUND_STATUS_UNSPECIFIED
)

func refundRequest(m commonv1.Method) *providerv1.CreateRefundRequest {
	return &providerv1.CreateRefundRequest{Method: m, ProviderPaymentId: "ref1", ReferenceId: "r1", ProviderKey: "refund-key1", AmountIdr: 3000}
}

func TestRefund(t *testing.T) {
	for name, tt := range map[string]struct {
		method                commonv1.Method
		channel, body, number string
		status                providerv1.RefundStatus
	}{
		"DANA":      {dana, "EMONEY_DANA_SNAP", refundedDANA, "FK5HGNQlajtthYHQsq3", succeeded},
		"ShopeePay": {shopeepay, "EMONEY_SHOPEE_PAY_SNAP", refundedShopeePay, "503988464067955994", succeeded},
		// From the docs. The wallet of the customer is full.
		"ShopeePay pays later": {shopeepay, "EMONEY_SHOPEE_PAY_SNAP", with(t, refundedShopeePay, `Status":"00"`, `Status":"03"`), "503988464067955994", refundPending},
	} {
		c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if want := `{"additionalInfo":{"channel":"` + tt.channel + `"},"originalPartnerReferenceNo":"ref1","partnerRefundNo":"r1","reason":"Refund",` +
				`"refundAmount":{"value":"3000.00","currency":"IDR"}}`; r.URL.Path != refundPath || string(raw) != want {
				t.Errorf("%s: got %s\n%s, want\n%s", name, r.URL, raw, want)
			}
			if got := r.Header.Get("X-EXTERNAL-ID"); got != "refund-key1" {
				t.Errorf("E84 %s: the external ID is %q", name, got)
			}
			answer(200, tt.body)(w, r)
		})
		want := &providerv1.CreateRefundResponse{Outcome: confirmed, Refund: &providerv1.Refund{ProviderRefundId: tt.number, ReferenceId: "r1", AmountIdr: 3000, Status: tt.status}}
		if got := c.Refund(t.Context(), refundRequest(tt.method)); !proto.Equal(got, want) || hits.Load() != 1 {
			t.Errorf("%s: got %v after %d requests", name, got, hits.Load())
		}
	}
}

func TestRefundFailures(t *testing.T) {
	refuse := func(http int, code string) http.HandlerFunc {
		return answer(http, `{"responseCode":"`+code+`","responseMessage":"No."}`)
	}
	change := func(body string, changes ...string) http.HandlerFunc { return answer(200, with(t, body, changes...)) }
	for _, tt := range []struct {
		name   string
		handle http.HandlerFunc
		want   providerv1.Outcome
		code   string
	}{
		{"E72 timeout", hang, ambiguous, ""},
		{"E72 connection lost", cut, ambiguous, ""},
		{"E72 500", refuse(500, "5005800"), ambiguous, "5005800"},
		{"E72 500 with a refund", answer(500, refundedDANA), ambiguous, "2005800"},
		{"E72 502 in HTML", answer(502, `<html>`), ambiguous, "HTTP 502"},
		{"E72 408", answer(408, ``), ambiguous, "HTTP 408"},
		// These are answers of the sandbox.
		{"E83 our reference is there already", refuse(409, "4095815"), ambiguous, "4095815"},
		{"E83 our key is there already", refuse(409, "4095800"), ambiguous, "4095800"},
		{"E76", refuse(403, "4035815"), rejected, "4035815"},
		{"E77", refuse(400, "4005801"), rejected, "4005801"},
		{"not paid", refuse(404, "4045801"), rejected, "4045801"},

		{"another 404", refuse(404, "4045800"), ambiguous, "4045800"},
		{"404 in HTML", answer(404, `<html>`), ambiguous, "HTTP 404"},
		{"500 with the code of no payment", refuse(500, "4045801"), ambiguous, "4045801"},
		{"401", refuse(401, "4015800"), rejected, "4015800"},
		{"429", answer(429, ``), rejected, "HTTP 429"},
		{"not JSON", answer(200, `{"responseCode":"2005800`), ambiguous, "HTTP 200"},
		{"a status that we cannot read", change(refundedDANA, `"responseMessage"`, `"additionalInfo":"","responseMessage"`), ambiguous, "2005800"},
		{"another code", change(refundedDANA, "2005800", "4045801"), ambiguous, "4045801"},
		{"another refund", change(refundedDANA, `"r1"`, `"r2"`), ambiguous, "2005800"},
		{"another amount", change(refundedDANA, "3000.00", "5000.00"), ambiguous, "2005800"},
		{"another currency", change(refundedDANA, "IDR", "USD"), ambiguous, "2005800"},
		// In the list of refunds, 04 is a failure. Here it is a refunded payment.
		{"refunded", change(refundedShopeePay, `Status":"00"`, `Status":"04"`), ambiguous, "2005800"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == settle {
					answer(200, refunded)(w, r)
					return
				}
				tt.handle(w, r)
			})
			// net/http may repeat a request on a connection that it has used before.
			if _, _, err := c.FindRefunds(t.Context(), "key1", "ref1"); err != nil {
				t.Fatal(err)
			}
			c.createTimeout = 200 * time.Millisecond
			start := time.Now()
			got := c.Refund(t.Context(), refundRequest(shopeepay))
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("payment-service would not wait %s", took)
			}
			if got.Outcome != tt.want || got.ProviderCode != tt.code || got.Refund != nil {
				t.Errorf("got %v", got)
			}
			if n := hits.Load() - 1; n != 1 {
				t.Errorf("sent %d refunds", n)
			}
		})
	}

	closed := httptest.NewServer(nil)
	closed.Close()
	if got := client(t, closed.URL).Refund(t.Context(), refundRequest(dana)); got.Outcome != notSent {
		t.Errorf("E71: got %v", got)
	}
	// The token comes from memory here, so only the refund fails.
	c, _ := server(t, answer(200, refundedDANA))
	if _, _, err := c.snap.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.snap.Address = closed.URL
	if got := c.Refund(t.Context(), refundRequest(dana)); got.Outcome != notSent {
		t.Errorf("E71 with a token: got %v", got)
	}
}

func TestFindRefunds(t *testing.T) {
	refund := func(id, key string, amount int64, s providerv1.RefundStatus) *providerv1.Refund {
		return &providerv1.Refund{ProviderRefundId: id, ReferenceId: key, AmountIdr: amount, Status: s}
	}
	first, second := refund("d1", "r1", 5000, succeeded), refund("d2", "r2", 2000, succeeded)
	for _, tt := range []struct {
		name string
		code int
		body string
		want []*providerv1.Refund
		ok   bool
	}{
		{"none", 200, settled, nil, true},
		{"some", 200, refunded, []*providerv1.Refund{first, second}, true},
		{"pending", 200, with(t, refunded, `refundStatus":"00"`, `refundStatus":"03"`), []*providerv1.Refund{refund("d1", "r1", 5000, refundPending), second}, true},
		{"failed", 200, with(t, refunded, `refundStatus":"00"`, `refundStatus":"04"`), []*providerv1.Refund{refund("d1", "r1", 5000, refundFailure), second}, true},
		{"a status that we do not know", 200, with(t, refunded, `refundStatus":"00"`, `refundStatus":"06"`), []*providerv1.Refund{refund("d1", "r1", 5000, refundStrange), second}, true},
		{"the payment is a success again", 200, with(t, refunded, `Status":"04"`, `Status":"00"`), []*providerv1.Refund{first, second}, true},

		// None of these may look like an empty list, or the same money goes back again.
		{"E80 404", 404, `{"responseCode":"4045501","responseMessage":"Transaction Not Found"}`, nil, false},
		{"E80 500", 500, settled, nil, false},
		{"E80 another code", 200, with(t, settled, "2005500", "5005500"), nil, false},
		{"E80 not JSON", 200, `<html>`, nil, false},
		{"E80 not paid", 200, with(t, settled, `Status":"00"`, `Status":"03"`), nil, false},
		{"E80 no status", 200, with(t, settled, `Status":"00"`, `Status":""`), nil, false},
		{"E80 another payment", 200, with(t, settled, "key1", "key2"), nil, false},
		{"E80 refunds without a list", 200, with(t, settled, `Status":"00"`, `Status":"04"`), nil, false},
		{"E80 no amount", 200, with(t, refunded, "2000.00", ""), nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.URL.Path != settle || string(body) != `{"originalPartnerReferenceNo":"ref1","serviceCode":"55"}` {
					t.Errorf("got %s %s", r.URL, body)
				}
				answer(tt.code, tt.body)(w, r)
			})
			id, found, err := c.FindRefunds(t.Context(), "key1", "ref1")
			if (err == nil) != tt.ok || (id == "ref1") != tt.ok || hits.Load() != 1 {
				t.Fatalf("got %q, %v, %v after %d requests", id, found, err, hits.Load())
			}
			if !proto.Equal(&providerv1.FindRefundsResponse{Refunds: found}, &providerv1.FindRefundsResponse{Refunds: tt.want}) {
				t.Errorf("got %v", found)
			}
		})
	}

	c, _ := server(t, hang)
	c.findTimeout = 200 * time.Millisecond
	start := time.Now()
	if id, _, err := c.FindRefunds(t.Context(), "key1", "ref1"); err == nil || id != "" || time.Since(start) > 3*time.Second {
		t.Errorf("timeout: got %q, %v after %s", id, err, time.Since(start))
	}
}

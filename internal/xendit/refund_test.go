package xendit

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// Answers of the sandbox, without the fields that we do not read.
const (
	paidRequest = `{"payment_request_id":"pr-1","reference_id":"ref1","status":"SUCCEEDED","latest_payment_id":"py-1"}`
	madeRefund  = `{"refund_id":"rfd-1","reference_id":"r1","payment_id":"py-1","status":"PENDING","amount":3000,"channel_code":"QRIS"}`
)

var (
	refundRequest = &providerv1.CreateRefundRequest{Method: commonv1.Method_METHOD_QRIS, ProviderPaymentId: "py-1", ReferenceId: "r1", ProviderKey: "key1", AmountIdr: 3000}
	pendingRefund = &providerv1.Refund{ProviderRefundId: "rfd-1", ReferenceId: "r1", AmountIdr: 3000, Status: providerv1.RefundStatus_REFUND_STATUS_PENDING}
)

func TestRefundable(t *testing.T) {
	for m, want := range map[commonv1.Method]bool{
		commonv1.Method_METHOD_QRIS: true, commonv1.Method_METHOD_DANA: true, commonv1.Method_METHOD_SHOPEEPAY: true,
		commonv1.Method_METHOD_VA: false, commonv1.Method_METHOD_OVO: false, commonv1.Method_METHOD_UNSPECIFIED: false,
	} {
		if got := Refundable(m); got != want {
			t.Errorf("%s: got %v", m, got)
		}
	}
}

func TestRefund(t *testing.T) {
	c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		key, _, _ := r.BasicAuth()
		want := map[string]any{"reference_id": "r1", "payment_id": "py-1", "amount": 3000.0, "reason": "REQUESTED_BY_CUSTOMER"}
		if fmt.Sprint(in) != fmt.Sprint(want) || r.URL.Path != "/v3/refunds" || r.Method != "POST" || key != "test-key" || r.Header.Get("api-version") != "2024-11-11" {
			t.Errorf("got %s %s %v", r.Method, r.URL, in)
		}
		answer(200, madeRefund)(w, r)
	})
	got := c.Refund(t.Context(), refundRequest)
	if want := (&providerv1.CreateRefundResponse{Outcome: providerv1.Outcome_OUTCOME_CONFIRMED, Refund: pendingRefund}); !proto.Equal(got, want) || hits.Load() != 1 {
		t.Errorf("got %v after %d requests", got, hits.Load())
	}
}

func TestRefundFailures(t *testing.T) {
	const (
		rejected  = providerv1.Outcome_OUTCOME_REJECTED
		ambiguous = providerv1.Outcome_OUTCOME_AMBIGUOUS
	)
	change := func(old, new string) http.HandlerFunc {
		if !strings.Contains(madeRefund, old) {
			t.Fatalf("no %s in the answer", old)
		}
		return answer(200, strings.Replace(madeRefund, old, new, 1))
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
		{"E72 500", answer(500, `{"error_code":"SERVER_ERROR"}`), ambiguous, "SERVER_ERROR"},
		{"E72 408", answer(408, ``), ambiguous, "HTTP 408"},
		{"E72 409", answer(409, `{"error_code":"DUPLICATE_ERROR"}`), ambiguous, "DUPLICATE_ERROR"},
		{"404", answer(404, `{"error_code":"DATA_NOT_FOUND"}`), ambiguous, "DATA_NOT_FOUND"},
		{"E74", answer(400, `{"error_code":"REFUND_IN_PROGRESS"}`), ambiguous, "REFUND_IN_PROGRESS"},
		{"E75", answer(403, `{"error_code":"INELIGIBLE_TRANSACTION"}`), ambiguous, "INELIGIBLE_TRANSACTION"},
		{"E76", answer(400, `{"error_code":"REFUND_AMOUNT_EXCEEDED"}`), rejected, "REFUND_AMOUNT_EXCEEDED"},
		{"E77", answer(400, `{"error_code":"REFUND_NOT_SUPPORTED"}`), rejected, "REFUND_NOT_SUPPORTED"},
		{"401", answer(401, `{"error_code":"INVALID_API_KEY"}`), rejected, "INVALID_API_KEY"},
		{"429", answer(429, ``), rejected, "HTTP 429"},
		{"not JSON", answer(200, `{"refund_id":"rfd`), ambiguous, ""},
		{"no ID", change(`"rfd-1"`, `""`), ambiguous, ""},
		{"another reference", change(`"r1"`, `"r2"`), ambiguous, ""},
		{"another amount", change("3000", "3001"), ambiguous, ""},
		{"unknown status", change("PENDING", "NEW"), ambiguous, ""},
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
			// net/http may repeat a request on a connection that it has used before.
			if _, err := c.Find(t.Context(), request.GetMethod(), "ref1"); err != nil {
				t.Fatal(err)
			}
			got := c.Refund(t.Context(), refundRequest)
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
		if got := New(closed.URL, "test-key").Refund(t.Context(), refundRequest); got.Outcome != providerv1.Outcome_OUTCOME_NOT_SENT {
			t.Errorf("got %v", got)
		}
	})
}

func TestFindRefunds(t *testing.T) {
	done := strings.NewReplacer("rfd-1", "rfd-2", `"r1"`, `"r2"`, "PENDING", "SUCCEEDED").Replace(madeRefund)
	failed := strings.NewReplacer("rfd-1", "rfd-3", `"r1"`, `"r3"`, "PENDING", "FAILED").Replace(madeRefund)
	strange := strings.NewReplacer("rfd-1", "rfd-4", `"r1"`, `"r4"`, "PENDING", "NEW").Replace(madeRefund)
	statuses := map[string]providerv1.RefundStatus{"r1": 1, "r2": 2, "r3": 3, "r4": 0}
	for _, tt := range []struct {
		name          string
		request, list http.HandlerFunc
		paymentID     string
		refunds       int // -1 for an error
	}{
		{"none yet", answer(200, paidRequest), answer(200, `[]`), "py-1", 0},
		{"every status", answer(200, paidRequest), answer(200, "["+madeRefund+","+done+","+failed+","+strange+"]"), "py-1", 4},
		{"no refund of a wallet", answer(200, paidRequest), answer(404, `{"error_code":"DATA_NOT_FOUND","message":"Refunds not found. Please check your query again."}`), "py-1", 0},
		{"unknown payment", answer(200, paidRequest), answer(404, `{"error_code":"DATA_NOT_FOUND","message":"Payment not found"}`), "", -1},
		{"E81 no payment ID", answer(200, strings.Replace(paidRequest, "py-1", "", 1)), cut, "", 0},
		{"another payment", answer(200, strings.Replace(paidRequest, "ref1", "ref2", 1)), answer(200, `[]`), "", -1},
		{"refund of another payment", answer(200, paidRequest), answer(200, "["+strings.Replace(madeRefund, "py-1", "py-2", 1)+"]"), "", -1},
		{"no list", answer(200, paidRequest), answer(200, `null`), "", -1},
		{"an object", answer(200, paidRequest), answer(200, `{}`), "", -1},
		{"E80 list fails", answer(200, paidRequest), answer(500, `[]`), "", -1},
		{"E80 request fails", answer(503, paidRequest), answer(200, `[]`), "", -1},
		{"E80 lost", cut, cut, "", -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("api-version") != "2024-11-11" {
					t.Error("no version")
				}
				switch r.URL.String() {
				case "/v3/payment_requests/pr-1":
					tt.request(w, r)
				case "/v3/refunds?payment_id=py-1":
					tt.list(w, r)
				default:
					t.Errorf("got %s", r.URL)
				}
			})
			id, found, err := c.FindRefunds(t.Context(), "pr-1", "ref1")
			if (err != nil) != (tt.refunds < 0) || id != tt.paymentID || err == nil && len(found) != tt.refunds {
				t.Fatalf("got %q %v %v", id, found, err)
			}
			for _, r := range found {
				if r.GetStatus() != statuses[r.GetReferenceId()] || r.GetAmountIdr() != 3000 || r.GetProviderRefundId() == "" {
					t.Errorf("got %v", r)
				}
			}
		})
	}
}

// A name with the ID would give every payment its own operation.
func TestRefundSpans(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	before := otel.GetTracerProvider()
	otel.SetTracerProvider(trace.NewTracerProvider(trace.WithSpanProcessor(spans)))
	t.Cleanup(func() { otel.SetTracerProvider(before) })
	c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v3/payment_requests/") {
			answer(200, paidRequest)(w, r)
			return
		}
		answer(200, `[]`)(w, r)
	})
	if _, _, err := c.FindRefunds(t.Context(), "pr-1", "ref1"); err != nil {
		t.Fatal(err)
	}
	if got := spans.Ended(); len(got) != 2 || got[0].Name() != "xendit GET /v3/payment_requests/{id}" || got[1].Name() != "xendit GET /v3/refunds" {
		t.Errorf("spans %v", got)
	}
}

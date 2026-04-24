package doku

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
)

// Made from the docs, as there is no answer of the sandbox. It has an amount and
// a time of payment, whatever the status says.
const foundQR = `{"responseCode":"2005100","responseMessage":"Successful","originalReferenceNo":"doku-1","originalPartnerReferenceNo":"ref1","serviceCode":"47",
	"latestTransactionStatus":"00","paidTime":"2026-12-27T19:40:12+07:00","amount":{"value":"10000.00","currency":"IDR"}}`

func TestFindQRIS(t *testing.T) {
	for status, want := range map[string]providerv1.TransactionStatus{
		"00": paid, "04": paid, "01": waiting, "02": waiting, "03": waiting, "05": failure, "06": failure, "07": strange, "08": strange, "": strange,
	} {
		c, hits := server(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path != "/snap-adapter/b2b/v1.0/qr/qr-mpm-query" ||
				string(body) != `{"merchantId":"merchant","originalPartnerReferenceNo":"ref1","originalReferenceNo":"doku-1","serviceCode":"47"}` {
				t.Errorf("got %s %s", r.URL, body)
			}
			if id := r.Header.Get("X-EXTERNAL-ID"); id == "" || id == "doku-1" || id == "ref1" {
				t.Errorf("the external ID of the search is %q", id)
			}
			answer(200, with(t, foundQR, `"00"`, `"`+status+`"`))(w, r)
		})
		tx := &providerv1.Transaction{ProviderTransactionId: "doku-1", Status: want, AmountIdr: 10000}
		if want == paid {
			tx.PaidAt = timestamppb.New(time.Date(2026, 12, 27, 12, 40, 12, 0, time.UTC))
		}
		if got, err := c.Find(t.Context(), qris, "ref1", "doku-1"); err != nil || len(got) != 1 || !proto.Equal(got[0], tx) {
			t.Errorf("%q: got %v, %v", status, got, err)
		}
		if hits.Load() != 1 {
			t.Errorf("%q: sent %d requests", status, hits.Load())
		}
	}
}

// Nothing may look like an empty list, because that ends an attempt.
func TestFindQRISFailures(t *testing.T) {
	change := func(old, new string) http.HandlerFunc { return answer(200, with(t, foundQR, old, new)) }
	for name, handle := range map[string]http.HandlerFunc{
		"timeout":            hang,
		"connection lost":    cut,
		"not found":          answer(404, `{"responseCode":"4045101","responseMessage":"Transaction Not Found"}`),
		"500":                answer(500, foundQR),
		"not JSON":           answer(200, `<html>`),
		"another code":       change("2005100", "4045101"),
		"another ID":         change("doku-1", "doku-2"),
		"no ID":              change("doku-1", ""),
		"another reference":  change("ref1", "ref2"),
		"no reference":       change("ref1", ""),
		"no amount":          change(`"amount":{"value":"10000.00","currency":"IDR"}`, `"amount":null`),
		"zero":               change("10000.00", "0.00"),
		"negative":           change("10000.00", "-10000.00"),
		"a part of a rupiah": change("10000.00", "10000.50"),
	} {
		c, _ := server(t, handle)
		c.findTimeout = 200 * time.Millisecond
		start := time.Now()
		if got, err := c.Find(t.Context(), qris, "ref1", "doku-1"); err == nil || got != nil || time.Since(start) > 3*time.Second {
			t.Errorf("%s: got %v, %v after %s", name, got, err, time.Since(start))
		}
	}
}

// Without the ID of DOKU there is nothing to ask, not even for a token.
func TestFindQRISWithoutID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("got %s", r.URL) }))
	defer srv.Close()
	if got, err := client(t, srv.URL).Find(t.Context(), qris, "ref1", ""); err == nil || got != nil {
		t.Errorf("got %v, %v", got, err)
	}
}

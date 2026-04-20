package xendit

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	commonv1 "github.com/shoelfikar/payment-shared/gen/common/v1"
)

// Every request has a span that shows how it ended, also when no answer came.
func TestSpans(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	before := otel.GetTracerProvider()
	otel.SetTracerProvider(trace.NewTracerProvider(trace.WithSpanProcessor(spans)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTracerProvider(before) })
	const status = "http.response.status_code"
	for name, tt := range map[string]struct {
		handle http.HandlerFunc
		status codes.Code
		code   string
	}{
		"answered": {answer(http.StatusCreated, created), codes.Unset, "201"},
		"refused":  {answer(http.StatusBadRequest, `{"error_code":"API_VALIDATION_ERROR"}`), codes.Error, "400"},
		"lost":     {cut, codes.Error, ""},
	} {
		t.Run(name, func(t *testing.T) {
			spans.Reset()
			c, _ := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("traceparent") != "" {
					t.Error("Xendit got our trace ID")
				}
				tt.handle(w, r)
			})
			c.Create(t.Context(), request)
			got := spans.Ended()
			if len(got) != 1 || got[0].Name() != "xendit POST /v3/payment_requests" || got[0].Status().Code != tt.status {
				t.Fatalf("spans %v", got)
			}
			code := ""
			for _, a := range got[0].Attributes() {
				if a.Key == status {
					code = a.Value.Emit()
				}
			}
			if code != tt.code || (tt.status == codes.Error && tt.code == "") != (got[0].Status().Description != "") {
				t.Errorf("code %q, status %v", code, got[0].Status())
			}
			if all := fmt.Sprint(got[0].Attributes(), got[0].Status()); strings.Contains(all, "test-key") {
				t.Errorf("the key is in the span: %s", all)
			}
		})
	}
	t.Run("search", func(t *testing.T) {
		spans.Reset()
		c, _ := server(t, answer(http.StatusOK, `{"data":[],"has_more":false}`))
		if _, err := c.Find(t.Context(), commonv1.Method_METHOD_QRIS, "ref1", ""); err != nil {
			t.Fatal(err)
		}
		// A name with the reference would give every payment its own operation.
		if got := spans.Ended(); len(got) != 1 || got[0].Name() != "xendit GET /payment_requests" {
			t.Errorf("spans %v", got)
		}
	})
}

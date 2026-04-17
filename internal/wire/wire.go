// Package wire sends requests to the providers.
package wire

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// What another address answers says nothing about our create.
var client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Send sends the request once and returns the answer. If there is an error, sent
// tells whether a part of the request may have left this process. The span gets
// the name, which must not have an ID in it.
func Send(ctx context.Context, timeout time.Duration, name string, req *http.Request) (code int, answer []byte, sent bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Our trace stays here. A provider has no use for its ID.
	ctx, span := otel.Tracer("provider-service").Start(ctx, name, trace.WithSpanKind(trace.SpanKindClient))
	defer func() {
		if code != 0 {
			span.SetAttributes(attribute.Int("http.response.status_code", code))
		}
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
		} else if code >= 400 {
			span.SetStatus(codes.Error, "")
		}
		span.End()
	}()
	// Nothing is written before there is a connection, with TLS already set up.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	req = req.WithContext(ctx)
	// net/http cannot repeat a request whose body it cannot read again.
	req.GetBody = nil
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, connected.Load(), err
	}
	defer res.Body.Close()
	answer, err = io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, answer, true, err
}

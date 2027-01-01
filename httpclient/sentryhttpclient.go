// Package sentryhttpclient provides Sentry integration for Requests modules to enable distributed tracing between services.
// It is compatible with `net/http.RoundTripper`.
//
//	import sentryhttpclient "github.com/getsentry/sentry-go/httpclient"
//
//	roundTrippper := sentryhttpclient.NewSentryRoundTripper(nil, nil)
//	client := &http.Client{
//		Transport: roundTripper,
//	}
//
//	request, err := client.Do(request)
package sentryhttpclient

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/httputils"
	"github.com/getsentry/sentry-go/internal/traceutils"
)

// SentryRoundTripTracerOption provides a specific type in which defines the option for SentryRoundTripper.
type SentryRoundTripTracerOption func(*SentryRoundTripper)

// WithTracePropagationTargets configures additional trace propagation targets URL for the RoundTripper.
// Does not support regex patterns.
func WithTracePropagationTargets(targets []string) SentryRoundTripTracerOption {
	return func(t *SentryRoundTripper) {
		if targets != nil && t.tracePropagationTargets == nil {
			t.tracePropagationTargets = []string{}
		}
		t.tracePropagationTargets = append(t.tracePropagationTargets, targets...)
	}
}

// NewSentryRoundTripper provides a wrapper to existing http.RoundTripper to have required span data and trace headers for outgoing HTTP requests.
//
//   - If `nil` is passed to `originalRoundTripper`, it will use http.DefaultTransport instead.
func NewSentryRoundTripper(originalRoundTripper http.RoundTripper, opts ...SentryRoundTripTracerOption) http.RoundTripper {
	if originalRoundTripper == nil {
		originalRoundTripper = http.DefaultTransport
	}

	t := &SentryRoundTripper{
		originalRoundTripper: originalRoundTripper,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}

	return t
}

// SentryRoundTripper provides a http.RoundTripper implementation for Sentry Requests module.
type SentryRoundTripper struct {
	originalRoundTripper http.RoundTripper

	tracePropagationTargets []string
}

func (s *SentryRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	client := sentry.ClientFromContext(ctx)
	if !client.IsEnabled() {
		return s.originalRoundTripper.RoundTrip(request)
	}
	clientOptions := client.Options()
	propagate := s.shouldPropagate(request.URL.String(), clientOptions.TracePropagationTargets)

	// Only create the `http.client` span only if there is a parent span.
	parentSpan := sentry.SpanFromContext(ctx)
	if parentSpan == nil {
		if propagate {
			request = addTraceHeaders(ctx, request, clientOptions.PropagateTraceparent)
		}

		return s.originalRoundTripper.RoundTrip(request)
	}

	dc := sentry.DataCollection{}
	if clientOptions.DataCollection != nil {
		dc = *clientOptions.DataCollection
	}
	descriptionURL := url.URL{Scheme: request.URL.Scheme, Host: request.URL.Host, Path: request.URL.Path, RawPath: request.URL.RawPath}

	// An empty method means GET for client requests.
	method := cmp.Or(request.Method, http.MethodGet)
	ctx, span := sentry.StartSpan(ctx, fmt.Sprintf("%s %s", method, descriptionURL.String()), sentry.WithOpName("http.client"))
	defer span.Finish()

	if query := dc.FilterQueryString(request.URL.RawQuery); query != "" {
		span.SetData("http.query", "?"+query)
	}
	span.SetData("http.request.method", method)
	span.SetData("server.address", request.URL.Hostname())
	if port, err := strconv.Atoi(request.URL.Port()); err == nil {
		span.SetData("server.port", port)
	}
	for key, value := range filterOutgoingRequestHeaders(dc, request.Header) {
		span.SetData("http.request.header."+strings.ToLower(key), value)
	}
	if propagate {
		request = addTraceHeaders(ctx, request, clientOptions.PropagateTraceparent)
	} else {
		request = request.WithContext(ctx)
	}

	var requestBody *bodyRecorder
	hasRequestBody := request.Body != nil && request.Body != http.NoBody
	if dc.CollectHTTPBody(sentry.BodyOutgoingRequest) && hasRequestBody && request.ContentLength <= httputils.MaxBodyBytes {
		requestBody = &bodyRecorder{body: request.Body, buf: httputils.NewLimitedBuffer(httputils.MaxBodyBytes)}
		request.Body = requestBody
	}

	response, err := s.originalRoundTripper.RoundTrip(request)
	if body := requestBody.bytes(); len(body) > 0 {
		span.SetData("http.request.body.data", dc.FilterHTTPBody(body, request.Header.Get("Content-Type")))
	}
	if err != nil {
		span.Status = sentry.SpanStatusInternalError
		return response, err
	}

	if response != nil {
		span.Status = sentry.HTTPtoSpanStatus(response.StatusCode)
		span.SetData("http.response.status_code", response.StatusCode)
		if response.ContentLength >= 0 {
			span.SetData("http.response.body.size", response.ContentLength)
		}
		for key, value := range filterIncomingResponseHeaders(dc, response.Header) {
			span.SetData("http.response.header."+strings.ToLower(key), value)
		}
	}

	return response, err
}

// bodyRecorder records a request body as the transport reads it. The transport
// may still be reading when RoundTrip returns, so the buffer is guarded by mu
// and stops changing once the body has been read in full.
type bodyRecorder struct {
	body io.ReadCloser

	mu   sync.Mutex
	buf  *httputils.LimitedBuffer
	done bool
}

func (r *bodyRecorder) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.mu.Lock()
	if !r.done {
		_, _ = r.buf.Write(p[:n])
		r.done = err == io.EOF
	}
	r.mu.Unlock()
	return n, err
}

func (r *bodyRecorder) Close() error {
	return r.body.Close()
}

// bytes returns the body if it was read in full, and nil otherwise.
func (r *bodyRecorder) bytes() []byte {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.done || r.buf.Overflow() {
		return nil
	}
	return r.buf.Bytes()
}

func (s *SentryRoundTripper) shouldPropagate(requestURL string, clientTargets []string) bool {
	if clientTargets == nil && s.tracePropagationTargets == nil {
		return true
	}
	for _, target := range clientTargets {
		if strings.Contains(requestURL, target) {
			return true
		}
	}
	for _, target := range s.tracePropagationTargets {
		if strings.Contains(requestURL, target) {
			return true
		}
	}
	return false
}

func addTraceHeaders(ctx context.Context, request *http.Request, propagateTraceparent bool) *http.Request {
	trace, baggage, traceparent := traceutils.OutgoingHeaders(ctx, strings.Join(request.Header.Values(sentry.SentryBaggageHeader), ","), propagateTraceparent)
	if trace == "" {
		return request
	}
	request = request.Clone(ctx)
	if request.Header == nil {
		request.Header = make(http.Header)
	}
	request.Header.Set(sentry.SentryTraceHeader, trace)
	if baggage == "" {
		request.Header.Del(sentry.SentryBaggageHeader)
	} else {
		request.Header.Set(sentry.SentryBaggageHeader, baggage)
	}
	if propagateTraceparent {
		request.Header.Set(sentry.TraceparentHeader, traceparent)
	}
	return request
}

func filterOutgoingRequestHeaders(dc sentry.DataCollection, headers http.Header) map[string]string {
	return dc.FilterRequestHeaders(headerStringMap(headers, dc, "Cookie", dc.FilterCookies))
}

func filterIncomingResponseHeaders(dc sentry.DataCollection, headers http.Header) map[string]string {
	return dc.FilterResponseHeaders(headerStringMap(headers, dc, "Set-Cookie", dc.FilterSetCookies))
}

// headerStringMap flattens HTTP headers into a map. Cookie headers are parsed
// and filtered through the cookie collection settings via filterCookies
// before header filtering.
func headerStringMap(headers http.Header, dc sentry.DataCollection, cookieHeader string, filterCookies func([]string) string) map[string]string {
	if len(headers) == 0 {
		return nil
	}

	m := make(map[string]string, len(headers))
	for key, values := range headers {
		if len(values) == 0 {
			continue
		}

		value := strings.Join(values, ",")
		if strings.EqualFold(key, cookieHeader) {
			if !dc.CollectCookies() {
				continue
			}
			value = filterCookies(values)
			if value == "" {
				continue
			}
		}
		m[key] = value
	}
	return m
}

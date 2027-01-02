package sentryhttp_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/getsentry/sentry-go"
	sentryhttp "github.com/getsentry/sentry-go/http"
	"github.com/getsentry/sentry-go/internal/sentrytest"
	"github.com/getsentry/sentry-go/internal/testutils"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"
)

type contextKey struct{}

func TestNestedMiddlewarePreservesActiveTransaction(t *testing.T) {
	t.Parallel()

	fixture := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{TracesSampleRate: new(1.0)}))
	outerCtx, outer := sentry.StartSpan(fixture.NewContext(context.Background()), "outer")
	childCtx, child := sentry.StartSpan(outerCtx, "child")
	key := contextKey{}
	request := httptest.NewRequest(http.MethodGet, "http://example.test/nested", nil)
	request = request.WithContext(context.WithValue(childCtx, key, "preserved"))

	handler := sentryhttp.New(sentryhttp.Options{}).Handle(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		require.Equal(t, "preserved", r.Context().Value(key))
		require.Same(t, child, sentry.SpanFromContext(r.Context()))
		require.Same(t, outer, sentry.TransactionFromContext(r.Context()))
	}))
	handler.ServeHTTP(httptest.NewRecorder(), request)

	require.Equal(t, "outer", outer.Name)
	require.True(t, outer.EndTime.IsZero(), "nested middleware finished the outer transaction")
	child.Finish()
	outer.Finish()
	fixture.Flush()
	require.Len(t, fixture.Transactions(), 1)
}

func TestIncomingBaggageUsesAllHeaderLines(t *testing.T) {
	t.Parallel()

	fixture := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{TracesSampleRate: new(1.0)}))
	request := httptest.NewRequest(http.MethodGet, "http://example.test/baggage", nil)
	request.Header.Set(sentry.SentryTraceHeader, "11111111111111111111111111111111-2222222222222222-1")
	request.Header.Add(sentry.SentryBaggageHeader, "sentry-release=from-first-line")
	request.Header.Add(sentry.SentryBaggageHeader, "sentry-trace_id=11111111111111111111111111111111")
	request = request.WithContext(fixture.NewContext(request.Context()))

	handler := sentryhttp.New(sentryhttp.Options{}).Handle(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		baggage := sentry.TransactionFromContext(r.Context()).ToBaggage()
		require.Contains(t, baggage, "sentry-release=from-first-line")
		require.Contains(t, baggage, "sentry-trace_id=11111111111111111111111111111111")
	}))
	handler.ServeHTTP(httptest.NewRecorder(), request)
}

func TestPanicRecovery(t *testing.T) {
	t.Parallel()

	wrappedAbort := fmt.Errorf("wrapped: %w", http.ErrAbortHandler)
	for _, tt := range []struct {
		name       string
		value      any
		repanic    bool
		wantPanic  bool
		wantEvents int
	}{
		{"abort", http.ErrAbortHandler, false, true, 0},
		{"abort with repanic", http.ErrAbortHandler, true, true, 0},
		{"ordinary panic", "test", false, false, 1},
		{"ordinary panic with repanic", "test", true, true, 1},
		{"wrapped abort", wrappedAbort, false, false, 1},
		{"wrapped abort with repanic", wrappedAbort, true, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fixture := sentrytest.NewFixture(t)
			request := httptest.NewRequest(http.MethodGet, "http://example.test/panic", nil)
			request = request.WithContext(fixture.NewContext(request.Context()))
			handler := sentryhttp.New(sentryhttp.Options{
				Repanic:         tt.repanic,
				WaitForDelivery: true,
			}).HandleFunc(func(http.ResponseWriter, *http.Request) {
				panic(tt.value)
			})

			var recovered any
			func() {
				defer func() { recovered = recover() }()
				handler.ServeHTTP(httptest.NewRecorder(), request)
			}()
			var wantPanic any
			if tt.wantPanic {
				wantPanic = tt.value
			}
			if recovered != wantPanic {
				t.Errorf("recovered = %v, want %v", recovered, wantPanic)
			}
			fixture.Flush()
			if diff := cmp.Diff(tt.wantEvents, len(fixture.Events())); diff != "" {
				t.Errorf("Event count mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIntegration(t *testing.T) {
	largePayload := strings.Repeat("Large", 3*1024) // 15 KB

	tests := []struct {
		Path        string
		Method      string
		Body        string
		ContentType string
		Handler     http.Handler

		WantStatus      int
		WantEvent       *sentry.Event
		WantTransaction *sentry.Transaction
	}{
		{
			Path: "/panic",
			Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				panic("test")
			}),

			WantStatus: http.StatusOK,
			WantEvent: &sentry.Event{
				Level:   sentry.LevelFatal,
				Message: "test",
				Request: &sentry.Request{
					URL:    "/panic",
					Method: "GET",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
			},
			WantTransaction: &sentry.Transaction{
				Name: "GET /panic",
				Request: &sentry.Request{
					URL:    "/panic",
					Method: "GET",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "url"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodGet,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
		},
		{
			Path:        "/post",
			Method:      "POST",
			Body:        `{"safe":"value"}`,
			ContentType: "application/json",
			Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				sentry.CaptureMessage(r.Context(), "post: "+string(body))
			}),

			WantStatus: http.StatusOK,
			WantEvent: &sentry.Event{
				Level:   sentry.LevelInfo,
				Message: `post: {"safe":"value"}`,
				Request: &sentry.Request{
					URL:    "/post",
					Method: "POST",
					Data:   `{"safe":"value"}`,
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"Content-Length":  "16",
						"Content-Type":    "application/json",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
			},
			WantTransaction: &sentry.Transaction{
				Name: "POST /post",
				Request: &sentry.Request{
					URL:    "/post",
					Method: "POST",
					Data:   `{"safe":"value"}`,
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"Content-Length":  "16",
						"Content-Type":    "application/json",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "url"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodPost,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
		},
		{
			Path: "/get",
			Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				sentry.CaptureMessage(r.Context(), "get")
			}),

			WantStatus: http.StatusOK,
			WantEvent: &sentry.Event{
				Level:   sentry.LevelInfo,
				Message: "get",
				Request: &sentry.Request{
					URL:    "/get",
					Method: "GET",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
			},
			WantTransaction: &sentry.Transaction{
				Name: "GET /get",
				Request: &sentry.Request{
					URL:    "/get",
					Method: "GET",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "url"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodGet,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
		},
		{
			Path:   "/post/large",
			Method: "POST",
			Body:   largePayload,
			Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				sentry.CaptureMessage(r.Context(), fmt.Sprintf("post: %d KB", len(body)/1024))
			}),

			WantStatus: http.StatusOK,
			WantEvent: &sentry.Event{
				Level:   sentry.LevelInfo,
				Message: "post: 15 KB",
				Request: &sentry.Request{
					URL:    "/post/large",
					Method: "POST",
					// Actual request body omitted because too large.
					Data: "",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"Content-Length":  "15360",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
			},
			WantTransaction: &sentry.Transaction{
				Name: "POST /post/large",
				Request: &sentry.Request{
					URL:    "/post/large",
					Method: "POST",
					// Actual request body omitted because too large.
					Data: "",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"Content-Length":  "15360",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "url"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodPost,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
		},
		{
			Path:   "/post/body-ignored",
			Method: "POST",
			Body:   "client sends, server ignores, SDK doesn't read",
			Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				sentry.CaptureMessage(r.Context(), "body ignored")
			}),

			WantStatus: http.StatusOK,
			WantEvent: &sentry.Event{
				Level:   sentry.LevelInfo,
				Message: "body ignored",
				Request: &sentry.Request{
					URL:    "/post/body-ignored",
					Method: "POST",
					// Actual request body omitted because not read.
					Data: "",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"Content-Length":  "46",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
			},
			WantTransaction: &sentry.Transaction{
				Name: "POST /post/body-ignored",
				Request: &sentry.Request{
					URL:    "/post/body-ignored",
					Method: "POST",
					// Actual request body omitted because not read.
					Data: "",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"Content-Length":  "46",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "url"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodPost,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				}},
		},
	}

	eventsCh := make(chan *sentry.Event, len(tests))
	transactionsCh := make(chan *sentry.Transaction, len(tests))
	err := sentry.Init(sentry.ClientOptions{
		TracesSampleRate: new(1.0),
		DataCollection:   &sentry.DataCollection{},
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			eventsCh <- event
			return event
		},
		BeforeSendTransaction: func(tx *sentry.Transaction, _ *sentry.EventHint) *sentry.Transaction {
			transactionsCh <- tx
			return tx
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	sentryHandler := sentryhttp.New(sentryhttp.Options{})
	handler := func(w http.ResponseWriter, r *http.Request) {
		if sentry.ScopeFromContext(r.Context()) == nil {
			t.Error("request context does not carry a scope")
		}
		if sentry.TransactionFromContext(r.Context()) == nil {
			t.Error("request context does not carry a transaction")
		}
		for _, tt := range tests {
			if r.URL.Path == tt.Path {
				tt.Handler.ServeHTTP(w, r)
				return
			}
		}
		t.Errorf("Unhandled request: %#v", r)
	}
	srv := httptest.NewServer(sentryHandler.HandleFunc(handler))
	defer srv.Close()

	c := srv.Client()
	c.Timeout = time.Second

	var want []*sentry.Event
	var wantTrans []*sentry.Transaction
	var wantCodes []sentry.SpanStatus

	for _, tt := range tests {
		wantRequest := tt.WantEvent.Request
		wantRequest.URL = srv.URL + wantRequest.URL
		wantRequest.Headers["Host"] = srv.Listener.Addr().String()
		want = append(want, tt.WantEvent)

		wantTransaction := tt.WantTransaction.Request
		wantTransaction.URL = srv.URL + wantTransaction.URL
		wantTransaction.Headers["Host"] = srv.Listener.Addr().String()
		wantTrans = append(wantTrans, tt.WantTransaction)
		wantCodes = append(wantCodes, sentry.HTTPtoSpanStatus(tt.WantStatus))

		req, err := http.NewRequest(tt.Method, srv.URL+tt.Path, strings.NewReader(tt.Body))
		if err != nil {
			t.Fatal(err)
		}
		if tt.ContentType != "" {
			req.Header.Set("Content-Type", tt.ContentType)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK {
			t.Errorf("Status code = %d", res.StatusCode)
		}
		res.Body.Close()
	}

	if ok := testutils.FlushWithTimeout(sentry.ClientFromContext(context.Background()), testutils.FlushTimeout()); !ok {
		t.Fatal("sentry.Flush timed out")
	}
	close(eventsCh)
	var got []*sentry.Event
	for e := range eventsCh {
		got = append(got, e)
	}
	opts := cmp.Options{
		cmpopts.IgnoreFields(
			sentry.Event{},
			"Contexts", "EventID", "Platform", "Modules",
			"Release", "Sdk", "ServerName", "Tags", "Timestamp",
		),
		cmpopts.IgnoreFields(sentry.Event{}, "sdkMetaData"),
		cmpopts.IgnoreFields(
			sentry.Request{},
			"Env",
		),
	}
	if diff := cmp.Diff(want, got, opts); diff != "" {
		t.Fatalf("Events mismatch (-want +got):\n%s", diff)
	}

	close(transactionsCh)
	var gott []*sentry.Transaction
	var statusCodes []sentry.SpanStatus
	for e := range transactionsCh {
		gott = append(gott, e)
		statusCodes = append(statusCodes, e.Trace.Status)
	}

	optstrans := cmp.Options{
		cmpopts.IgnoreFields(
			sentry.Transaction{},
			"Contexts", "EventID", "Platform",
			"Release", "Sdk", "ServerName",
			"StartTime", "EndTime", "Spans",
		),
		cmpopts.IgnoreFields(
			sentry.TraceContext{},
			"TraceID", "SpanID", "Origin",
		),
		cmpopts.IgnoreFields(
			sentry.Request{},
			"Env",
		),
	}
	if diff := cmp.Diff(wantTrans, gott, optstrans); diff != "" {
		t.Fatalf("Transaction mismatch (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(wantCodes, statusCodes, cmp.Options{}); diff != "" {
		t.Fatalf("Transaction status codes mismatch (-want +got):\n%s", diff)
	}
}

func TestInformationalResponsePreservesFinalStatus(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		headers []int
		status  int
	}{
		{"server error", []int{http.StatusEarlyHints}, http.StatusInternalServerError},
		{"implicit success", []int{http.StatusEarlyHints}, http.StatusOK},
		{"multiple informational", []int{http.StatusContinue, http.StatusEarlyHints, http.StatusEarlyHints}, http.StatusCreated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{TracesSampleRate: new(1.0)}))
			handler := sentryhttp.New(sentryhttp.Options{}).HandleFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, status := range tt.headers {
					w.WriteHeader(status)
				}
				if tt.status != http.StatusOK {
					w.WriteHeader(tt.status)
				}
				_, err := io.WriteString(w, "body")
				if err != nil {
					t.Error(err)
				}
			})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r.WithContext(fixture.NewContext(r.Context())))
			}))
			defer server.Close()

			var informational []int
			trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
				informational = append(informational, code)
				return nil
			}}
			request, err := http.NewRequest(http.MethodGet, server.URL, nil)
			require.NoError(t, err)
			request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
			response, err := server.Client().Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, "body", string(body))
			require.Equal(t, tt.headers, informational)
			require.Equal(t, tt.status, response.StatusCode)

			fixture.Flush()
			transactions := fixture.Transactions()
			require.Len(t, transactions, 1)
			traceContext := transactions[0].Trace
			require.Equal(t, float64(tt.status), traceContext.Data["http.response.status_code"])
			require.Equal(t, sentry.HTTPtoSpanStatus(tt.status), traceContext.Status)
		})
	}
}

func TestEmptyCopyKeepsStatus(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		source io.Reader
		status int
	}{
		{"empty source", strings.NewReader(""), http.StatusNoContent},
		{"failing source", iotest.ErrReader(io.ErrUnexpectedEOF), http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{TracesSampleRate: new(1.0)}))
			handler := sentryhttp.New(sentryhttp.Options{}).HandleFunc(func(w http.ResponseWriter, _ *http.Request) {
				// Hide WriteTo, so that io.Copy uses ReadFrom of the response writer.
				_, _ = io.Copy(w, struct{ io.Reader }{tt.source})
				w.WriteHeader(tt.status)
			})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(w, r.WithContext(fixture.NewContext(r.Context())))
			}))
			defer server.Close()

			response, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			fixture.Flush()

			got := []any{response.StatusCode, fixture.Transactions()[0].Trace.Data["http.response.status_code"]}
			if diff := cmp.Diff([]any{tt.status, float64(tt.status)}, got); diff != "" {
				t.Errorf("response and transaction status mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHijackedConnectionStatus(t *testing.T) {
	t.Parallel()

	takeOver := func(w http.ResponseWriter, response string) error {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return err
		}
		defer conn.Close()
		_, err = io.WriteString(conn, response)
		return err
	}

	for _, tt := range []struct {
		name       string
		handler    func(http.ResponseWriter) error
		wantClient int
		wantStatus sentry.SpanStatus
		wantData   any
	}{
		{
			name: "upgrade written to the connection",
			handler: func(w http.ResponseWriter) error {
				return takeOver(w, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
			},
			wantClient: http.StatusSwitchingProtocols,
		},
		{
			name: "error written to the connection",
			handler: func(w http.ResponseWriter) error {
				return takeOver(w, "HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n")
			},
			wantClient: http.StatusServiceUnavailable,
		},
		{
			name: "upgrade sent before the takeover",
			handler: func(w http.ResponseWriter) error {
				w.Header().Set("Connection", "Upgrade")
				w.Header().Set("Upgrade", "test")
				w.WriteHeader(http.StatusSwitchingProtocols)
				return takeOver(w, "")
			},
			wantClient: http.StatusSwitchingProtocols,
			wantStatus: sentry.SpanStatusOK,
			wantData:   float64(http.StatusSwitchingProtocols),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fixture := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{TracesSampleRate: new(1.0)}))
			handler := sentryhttp.New(sentryhttp.Options{}).HandleFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := tt.handler(w); err != nil {
					t.Error(err)
				}
			})
			done := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				handler.ServeHTTP(w, r.WithContext(fixture.NewContext(r.Context())))
			}))
			defer server.Close()

			response, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			<-done
			fixture.Flush()

			trace := fixture.Transactions()[0].Trace
			got := []any{response.StatusCode, trace.Status, trace.Data["http.response.status_code"]}
			if diff := cmp.Diff([]any{tt.wantClient, tt.wantStatus, tt.wantData}, got); diff != "" {
				t.Errorf("client status, transaction status and recorded code mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

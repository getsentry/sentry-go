package sentryiris_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	stdhttptest "net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/sentrytest"
	"github.com/getsentry/sentry-go/internal/testutils"
	sentryiris "github.com/getsentry/sentry-go/iris"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/kataras/iris/v12"
	"github.com/kataras/iris/v12/httptest"
)

func TestIntegration(t *testing.T) {
	largePayload := strings.Repeat("Large", 3*1024) // 15 KB

	tests := []struct {
		RequestPath string
		RoutePath   string
		Method      string
		WantStatus  int
		Body        string
		ContentType string
		Handler     iris.Handler

		WantEvent       *sentry.Event
		WantTransaction *sentry.Transaction
	}{
		{
			RequestPath: "/panic/1",
			RoutePath:   "/panic/{id}",
			Method:      "GET",
			WantStatus:  200,
			Handler: func(_ iris.Context) {
				panic("test")
			},
			WantTransaction: &sentry.Transaction{
				Name: "GET /panic/{id}",
				Request: &sentry.Request{
					URL:    "/panic/1",
					Method: "GET",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "route"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodGet,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
			WantEvent: &sentry.Event{
				Level: sentry.LevelFatal,
				Exception: []sentry.Exception{
					{
						Type:      "panic",
						Value:     "test",
						Mechanism: &sentry.Mechanism{Type: sentry.SpanOriginIris, Handled: new(false)},
					},
				},
				Request: &sentry.Request{
					URL:    "/panic/1",
					Method: "GET",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
			},
		},
		// FIXME: Iris does not accept nil handler, therefore this 404 test case will be invalid.
		// {
		// 	RequestPath: "/404/1",
		// 	RoutePath:   "",
		// 	Method:      "GET",
		// 	WantStatus:  404,
		// 	Handler:     nil,
		// 	WantTransaction: &sentry.Transaction{
		// 		Level:       sentry.LevelInfo,
		// 		Type:        "transaction",
		// 		Transaction: "GET /404/1",
		// 		Request: &sentry.Request{
		// 			URL:    "/404/1",
		// 			Method: "GET",
		// 			Headers: map[string]string{
		// 				"Accept-Encoding": "gzip",
		// 				"User-Agent":      "Go-http-client/1.1",
		// 			},
		// 		},
		// 		TransactionInfo: &sentry.TransactionInfo{Source: "url"},
		// 		Extra:           map[string]interface{}{"http.request.method": string("GET")},
		// 	},
		// 	WantEvent: nil,
		// },
		{
			RequestPath: "/post",
			RoutePath:   "/post",
			Method:      "POST",
			WantStatus:  200,
			Body:        `{"safe":"value"}`,
			ContentType: "application/json",
			Handler: func(ctx iris.Context) {
				body, err := io.ReadAll(ctx.Request().Body)
				if err != nil {
					t.Error(err)
				}
				sentry.CaptureMessage(ctx.Request().Context(), "post: "+string(body))
				ctx.StatusCode(http.StatusOK)
				_ = ctx.JSON(map[string]any{"status": "ok"})
			},
			WantTransaction: &sentry.Transaction{
				Name: "POST /post",
				Request: &sentry.Request{
					URL:    "/post",
					Method: "POST",
					Data:   `{"safe":"value"}`,
					Headers: map[string]string{
						"Content-Length":  "16",
						"Content-Type":    "application/json",
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "route"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodPost,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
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
		},
		{
			RequestPath: "/get",
			RoutePath:   "/get",
			Method:      "GET",
			WantStatus:  200,
			Handler: func(ctx iris.Context) {
				sentry.CaptureMessage(ctx.Request().Context(), "get")
				ctx.StatusCode(http.StatusOK)
				_ = ctx.JSON(map[string]any{"status": "get"})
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
				TransactionInfo: &sentry.TransactionInfo{Source: "route"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodGet,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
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
		},
		{
			RequestPath: "/post/large",
			RoutePath:   "/post/large",
			Method:      "POST",
			WantStatus:  200,
			Body:        largePayload,
			Handler: func(ctx iris.Context) {
				body, err := io.ReadAll(ctx.Request().Body)
				if err != nil {
					t.Error(err)
				}
				sentry.CaptureMessage(ctx.Request().Context(), fmt.Sprintf("post: %d KB", len(body)/1024))
			},
			WantTransaction: &sentry.Transaction{
				Name: "POST /post/large",
				Request: &sentry.Request{
					URL:    "/post/large",
					Method: "POST",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"Content-Length":  strconv.Itoa(len(largePayload)),
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "route"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodPost,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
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
		},
		{
			RequestPath: "/post/body-ignored",
			RoutePath:   "/post/body-ignored",
			Method:      "POST",
			WantStatus:  200,
			Body:        "client sends, server ignores, SDK doesn't read",
			Handler: func(ctx iris.Context) {
				sentry.CaptureMessage(ctx.Request().Context(), "body ignored")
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
						"Content-Length":  strconv.Itoa(len("client sends, server ignores, SDK doesn't read")),
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "route"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodPost,
						"http.response.status_code": http.StatusOK,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusOK,
				},
			},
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
		},
		{
			RequestPath: "/badreq",
			RoutePath:   "/badreq",
			Method:      "GET",
			WantStatus:  400,
			Handler: func(ctx iris.Context) {
				ctx.StatusCode(http.StatusBadRequest)
				_ = ctx.JSON(map[string]any{"status": "bad_request"})
			},
			WantTransaction: &sentry.Transaction{
				Name: "GET /badreq",
				Request: &sentry.Request{
					URL:    "/badreq",
					Method: "GET",
					Headers: map[string]string{
						"Accept-Encoding": "gzip",
						"User-Agent":      "Go-http-client/1.1",
					},
				},
				TransactionInfo: &sentry.TransactionInfo{Source: "route"},
				Trace: sentry.TraceContext{
					Data: map[string]any{
						"http.request.method":       http.MethodGet,
						"http.response.status_code": http.StatusBadRequest,
					},
					Op:     "http.server",
					Status: sentry.SpanStatusInvalidArgument,
				},
			},
			WantEvent: nil,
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

	router := iris.New()
	router.Use(sentryiris.New(sentryiris.Options{}))

	for _, tt := range tests {
		if tt.Handler == nil {
			t.Logf("Handler is nil for %s %s", tt.Method, tt.RequestPath)
			continue
		}

		router.Handle(tt.Method, tt.RoutePath, tt.Handler)
	}

	srv := httptest.New(t, router, httptest.URL("http://example.com"))

	var want []*sentry.Event
	var wanttrans []*sentry.Transaction
	var wantCodes []sentry.SpanStatus
	for _, tt := range tests {
		if tt.WantEvent != nil && tt.WantEvent.Request != nil {
			wantRequest := tt.WantEvent.Request
			wantRequest.URL = "http://example.com" + wantRequest.URL
			wantRequest.Headers["Host"] = "example.com"
			want = append(want, tt.WantEvent)
		}
		wantTransaction := tt.WantTransaction.Request
		wantTransaction.URL = "http://example.com" + wantTransaction.URL
		wantTransaction.Headers["Host"] = "example.com"
		wanttrans = append(wanttrans, tt.WantTransaction)
		wantCodes = append(wantCodes, sentry.HTTPtoSpanStatus(tt.WantStatus))

		reqHeaders := map[string]string{
			"Accept-Encoding": "gzip",
			"User-Agent":      "Go-http-client/1.1",
		}

		if len(tt.Body) > 0 {
			reqHeaders["Content-Length"] = strconv.Itoa(len(tt.Body))
		}
		if tt.ContentType != "" {
			reqHeaders["Content-Type"] = tt.ContentType
		}

		res := srv.Request(tt.Method, tt.RequestPath).
			WithBytes([]byte(tt.Body)).
			WithHeaders(reqHeaders).
			Expect()

		res.Status(tt.WantStatus)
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
		cmpopts.IgnoreFields(sentry.Exception{}, "Stacktrace"),
		cmpopts.IgnoreFields(
			sentry.Event{},
			"Contexts", "EventID", "Platform", "Modules",
			"Release", "Sdk", "ServerName", "Tags", "Timestamp",
			"sdkMetaData",
		),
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
	if diff := cmp.Diff(wanttrans, gott, optstrans); diff != "" {
		t.Fatalf("Transaction mismatch (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff(wantCodes, statusCodes, cmp.Options{}); diff != "" {
		t.Fatalf("Transaction status codes mismatch (-want +got):\n%s", diff)
	}
}

func TestRequestContextState(t *testing.T) {
	err := sentry.Init(sentry.ClientOptions{
		TracesSampleRate: new(1.0),
	})
	if err != nil {
		t.Fatal(err)
	}

	router := iris.New()
	router.Use(sentryiris.New(sentryiris.Options{}))
	router.Get("/with-span", func(ctx iris.Context) {
		requestCtx := sentryiris.GetContext(ctx)
		if requestCtx != ctx.Request().Context() {
			t.Error("GetContext did not return the request context")
		}
		scope := sentry.ScopeFromContext(requestCtx)
		if scope == nil {
			t.Error("expecting scope to be not nil")
		}
		span := sentry.SpanFromContext(requestCtx)
		if span == nil {
			t.Error("expecting span to be not nil")
		}

		ctx.StatusCode(http.StatusOK)
	})

	srv := httptest.New(t, router)
	res := srv.Request(http.MethodGet, "/with-span").Expect()

	res.Status(http.StatusOK)

	if ok := testutils.FlushWithTimeout(sentry.ClientFromContext(context.Background()), testutils.FlushTimeout()); !ok {
		t.Fatal("sentry.Flush timed out")
	}
}

func TestAbortHandler(t *testing.T) {
	fixture := sentrytest.NewFixture(t)
	router := iris.New()
	router.Use(sentryiris.New(sentryiris.Options{}))
	router.Get("/", func(iris.Context) { panic(http.ErrAbortHandler) })
	if err := router.Build(); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if diff := cmp.Diff(http.ErrAbortHandler, recover(), cmpopts.EquateErrors()); diff != "" {
			t.Errorf("Panic mismatch (-want +got):\n%s", diff)
		}
		fixture.Flush()
		if diff := cmp.Diff(0, len(fixture.Events())); diff != "" {
			t.Errorf("Event count mismatch (-want +got):\n%s", diff)
		}
	}()
	request := stdhttptest.NewRequest(http.MethodGet, "/", nil)
	router.ServeHTTP(stdhttptest.NewRecorder(), request.WithContext(fixture.NewContext(request.Context())))
}

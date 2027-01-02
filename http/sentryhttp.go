// Package sentryhttp provides Sentry integration for servers based on the
// net/http package.
package sentryhttp

import (
	"net/http"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/httputils"
	"github.com/getsentry/sentry-go/internal/traceutils"
	"github.com/getsentry/sentry-go/internal/util"
)

// The identifier of the HTTP SDK.
const sdkIdentifier = "sentry.go.http"

// A Handler is an HTTP middleware factory that provides integration with
// Sentry.
type Handler struct {
	repanic         bool
	waitForDelivery bool
	timeout         time.Duration
}

// Options configure a Handler.
type Options struct {
	// Repanic configures whether to panic again after recovering from a panic.
	// Use this option if you have other panic handlers or want the default
	// behavior from Go's http package, as documented in
	// https://golang.org/pkg/net/http/#Handler.
	// http.ErrAbortHandler is always re-panicked without being reported to Sentry.
	Repanic bool
	// WaitForDelivery indicates, in case of a panic, whether to block the
	// current goroutine and wait until the panic event has been reported to
	// Sentry before repanicking or resuming normal execution.
	//
	// This option is normally not needed. Unless you need different behaviors
	// for different HTTP handlers, configure the SDK to use the
	// HTTPSyncTransport instead.
	//
	// Waiting (or using HTTPSyncTransport) is useful when the web server runs
	// in an environment that interrupts execution at the end of a request flow,
	// like modern serverless platforms.
	WaitForDelivery bool
	// Timeout for the delivery of panic events. Defaults to 2s. Only relevant
	// when WaitForDelivery is true.
	//
	// If the timeout is reached, the current goroutine is no longer blocked
	// waiting, but the delivery is not canceled.
	Timeout time.Duration
}

// New returns a new Handler. Use the Handle and HandleFunc methods to wrap
// existing HTTP handlers.
func New(options Options) *Handler {
	if options.Timeout == 0 {
		options.Timeout = sentry.DefaultFlushTimeout
	}

	return &Handler{
		repanic:         options.Repanic,
		timeout:         options.Timeout,
		waitForDelivery: options.WaitForDelivery,
	}
}

// Handle works as a middleware that wraps an existing http.Handler. A wrapped
// handler will recover from and report panics to Sentry, and provide access to
// a request-specific scope through the request context.
func (h *Handler) Handle(handler http.Handler) http.Handler {
	return h.handle(handler)
}

// HandleFunc is like Handle, but with a handler function parameter for cases
// where that is convenient. In particular, use it to wrap a handler function
// literal.
//
//	http.Handle(pattern, h.HandleFunc(func (w http.ResponseWriter, r *http.Request) {
//	    // handler code here
//	}))
func (h *Handler) HandleFunc(handler http.HandlerFunc) http.HandlerFunc {
	return h.handle(handler)
}

func (h *Handler) handle(handler http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		created := sentry.SpanFromContext(r.Context()) == nil
		ctx, scope := sentry.WithScope(r.Context())

		sentry.ClientFromContext(ctx).SetSDKIdentifier(sdkIdentifier)
		transactionSource := sentry.SourceURL
		if r.Pattern != "" {
			transactionSource = sentry.SourceRoute
		}
		options := []sentry.SpanOption{
			sentry.ContinueFromRequest(r),
			sentry.WithOpName("http.server"),
			sentry.WithTransactionSource(transactionSource),
			sentry.WithSpanOrigin(sentry.SpanOriginStdLib),
		}

		var transaction *sentry.Span
		var repanicked bool
		rw := httputils.NewWrapResponseWriter(w, r.ProtoMajor)
		if created {
			ctx, transaction = sentry.StartSpan(ctx,
				traceutils.GetHTTPSpanName(r),
				options...,
			)
			transaction.SetData("http.request.method", r.Method)
			defer func() {
				// r.Pattern is populated by ServeMux after routing, so we
				// read it here in the defer after the handler has run.
				if r.Pattern != "" {
					transaction.Name = traceutils.GetHTTPSpanName(r)
					transaction.Source = sentry.SourceRoute
				}
				if repanicked {
					// Code outside this middleware decides the response, if there is one.
					transaction.Status = sentry.SpanStatusInternalError
					transaction.Finish()
					return
				}
				// There is no status if the handler took over the connection.
				if status := rw.Status(); status != 0 {
					transaction.Status = sentry.HTTPtoSpanStatus(status)
					transaction.SetData("http.response.status_code", status)
				}
				transaction.Finish()
			}()
		}

		r = r.WithContext(ctx)
		scope.SetRequest(r)
		defer h.recoverWithSentry(r, &repanicked)

		handler.ServeHTTP(rw, r)
	}
}

func (h *Handler) recoverWithSentry(r *http.Request, repanicked *bool) {
	if err := recover(); err != nil {
		// Preserve net/http's connection abort without reporting an application error.
		if err == http.ErrAbortHandler {
			panic(err)
		}
		ctx := r.Context()
		eventID := sentry.Recover(ctx, err)
		if eventID != "" && h.waitForDelivery {
			util.FlushWithTimeout(sentry.ClientFromContext(ctx), h.timeout)
		}
		if h.repanic {
			*repanicked = true
			panic(err)
		}
	}
}

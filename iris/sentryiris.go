package sentryiris

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/util"
	"github.com/kataras/iris/v12"
)

// The identifier of the Iris SDK.
const (
	// sdkIdentifier is the identifier of the Iris SDK.
	sdkIdentifier = "sentry.go.iris"
)

type handler struct {
	repanic         bool
	waitForDelivery bool
	timeout         time.Duration
}

type Options struct {
	// Repanic configures whether Sentry should repanic after recovery, in most cases it should be set to true,
	// as iris.Default includes it's own Recovery middleware what handles http responses.
	Repanic bool
	// WaitForDelivery configures whether you want to block the request before moving forward with the response.
	// Because Iris's default Recovery handler doesn't restart the application,
	// it's safe to either skip this option or set it to false.
	WaitForDelivery bool
	// Timeout for the event delivery requests.
	Timeout time.Duration
}

// New returns a function that satisfies iris.Handler interface
// It can be used with Use() method.
func New(options Options) iris.Handler {
	if options.Timeout == 0 {
		options.Timeout = sentry.DefaultFlushTimeout
	}

	return (&handler{
		repanic:         options.Repanic,
		timeout:         options.Timeout,
		waitForDelivery: options.WaitForDelivery,
	}).handle
}

// GetContext returns the context associated with the current request.
func GetContext(ctx iris.Context) context.Context {
	return ctx.Request().Context()
}

func (h *handler) handle(ctx iris.Context) {
	r := ctx.Request()
	created := sentry.SpanFromContext(r.Context()) == nil
	requestCtx, scope := sentry.WithScope(r.Context())

	sentry.ClientFromContext(requestCtx).SetSDKIdentifier(sdkIdentifier)

	options := []sentry.SpanOption{
		sentry.ContinueFromRequest(r),
		sentry.WithOpName("http.server"),
		sentry.WithTransactionSource(sentry.SourceRoute),
		sentry.WithSpanOrigin(sentry.SpanOriginIris),
	}

	currentRoute := ctx.GetCurrentRoute()

	var transaction *sentry.Span
	var repanicked bool

	if created {
		requestCtx, transaction = sentry.StartSpan(
			requestCtx,
			fmt.Sprintf("%s %s", currentRoute.Method(), currentRoute.Path()),
			options...,
		)
		transaction.SetData("http.request.method", r.Method)
		defer func() {
			if repanicked {
				// Code outside this middleware decides the response, if there is one.
				transaction.Status = sentry.SpanStatusInternalError
				transaction.Finish()
				return
			}
			transaction.SetData("http.response.status_code", ctx.GetStatusCode())
			transaction.Status = sentry.HTTPtoSpanStatus(ctx.GetStatusCode())
			transaction.Finish()
		}()
	}

	r = r.WithContext(requestCtx)
	ctx.ResetRequest(r)
	scope.SetRequest(r)
	defer h.recoverWithSentry(r, &repanicked)
	ctx.Next()
}

func (h *handler) recoverWithSentry(r *http.Request, repanicked *bool) {
	if err := recover(); err != nil {
		// Let net/http abort the connection. Like net/http, don't match wrapped errors.
		if err == http.ErrAbortHandler {
			panic(err)
		}
		ctx := r.Context()
		eventID := sentry.Recover(ctx, err, sentry.WithMechanism(sentry.SpanOriginIris, false))
		if eventID != "" && h.waitForDelivery {
			util.FlushWithTimeout(sentry.ClientFromContext(ctx), h.timeout)
		}
		if h.repanic {
			*repanicked = true
			panic(err)
		}
	}
}

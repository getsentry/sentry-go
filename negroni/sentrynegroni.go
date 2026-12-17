package sentrynegroni

import (
	"net/http"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/httputils"
	"github.com/getsentry/sentry-go/internal/traceutils"
	"github.com/getsentry/sentry-go/internal/util"
	"github.com/urfave/negroni/v3"
)

// The identifier of the Negroni SDK.
const sdkIdentifier = "sentry.go.negroni"

type handler struct {
	repanic         bool
	waitForDelivery bool
	timeout         time.Duration
}

type Options struct {
	// Repanic configures whether Sentry should repanic after recovery, in most cases it should be set to true,
	// as negroni.Classic includes it's own Recovery middleware that handles http responses.
	Repanic bool
	// WaitForDelivery configures whether you want to block the request before moving forward with the response.
	// Because Negroni's default Recovery handler doesn't restart the application,
	// it's safe to either skip this option or set it to false.
	WaitForDelivery bool
	// Timeout for the event delivery requests.
	Timeout time.Duration
}

// New returns a handler struct which satisfies Negroni's middleware interface
// It can be used with New(), Use() or With() methods.
func New(options Options) negroni.Handler {
	if options.Timeout == 0 {
		options.Timeout = sentry.DefaultFlushTimeout
	}

	return &handler{
		repanic:         options.Repanic,
		timeout:         options.Timeout,
		waitForDelivery: options.WaitForDelivery,
	}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	created := sentry.SpanFromContext(r.Context()) == nil
	ctx, scope := sentry.WithScope(r.Context())

	sentry.ClientFromContext(ctx).SetSDKIdentifier(sdkIdentifier)

	options := []sentry.SpanOption{
		sentry.ContinueFromRequest(r),
		sentry.WithOpName("http.server"),
		sentry.WithTransactionSource(sentry.SourceURL),
		sentry.WithSpanOrigin(sentry.SpanOriginNegroni),
	}

	var transaction *sentry.Span
	var repanicked bool

	rw := httputils.NewWrapResponseWriter(w, r.ProtoMajor)

	if created {
		ctx, transaction = sentry.StartSpan(
			ctx,
			traceutils.GetHTTPSpanName(r),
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
			status := rw.Status()
			transaction.Status = sentry.HTTPtoSpanStatus(status)
			transaction.SetData("http.response.status_code", status)
			transaction.Finish()
		}()
	}

	r = r.WithContext(ctx)
	scope.SetRequest(r)
	defer h.recoverWithSentry(r, &repanicked)

	next(rw, r)
}

func (h *handler) recoverWithSentry(r *http.Request, repanicked *bool) {
	if err := recover(); err != nil {
		// Let net/http abort the connection. Like net/http, don't match wrapped errors.
		if err == http.ErrAbortHandler {
			panic(err)
		}
		ctx := r.Context()
		eventID := sentry.Recover(ctx, err, sentry.WithMechanism(sentry.SpanOriginNegroni, false))
		if eventID != "" && h.waitForDelivery {
			util.FlushWithTimeout(sentry.ClientFromContext(ctx), h.timeout)
		}
		if h.repanic {
			*repanicked = true
			panic(err)
		}
	}
}

// PanicHandlerFunc can be used for Negroni's default Recovery middleware option called PanicHandlerFunc,
// which let you "plug-in" to its own handler.
func PanicHandlerFunc(info *negroni.PanicInformation) {
	ctx, scope := sentry.WithScope(info.Request.Context())
	request := info.Request.WithContext(ctx)
	scope.SetRequest(request)
	sentry.Recover(ctx, info.RecoveredPanic, sentry.WithMechanism(sentry.SpanOriginNegroni, false))
}

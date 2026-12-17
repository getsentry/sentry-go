package sentryfasthttp

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/debuglog"
	"github.com/getsentry/sentry-go/internal/util"
	"github.com/valyala/fasthttp"
)

// sdkIdentifier is the identifier of the FastHTTP SDK.
const sdkIdentifier = "sentry.go.fasthttp"

type contextKey struct{}

type storedContext struct {
	ctx    context.Context
	cancel context.CancelFunc
	active bool
}

// Close lets fasthttp release the request context when it resets user values.
func (ctx *storedContext) Close() error {
	ctx.cancel()
	return nil
}

type Handler struct {
	repanic         bool
	waitForDelivery bool
	timeout         time.Duration
}

type Options struct {
	// Repanic configures whether Sentry should repanic after recovery, in most cases it should be set to false,
	// as fasthttp doesn't include it's own Recovery handler.
	Repanic bool
	// WaitForDelivery configures whether you want to block the request before moving forward with the response.
	// Because fasthttp doesn't include it's own Recovery handler, it will restart the application,
	// and event won't be delivered otherwise.
	WaitForDelivery bool
	// Timeout for the event delivery requests.
	Timeout time.Duration
}

// New returns a struct that provides Handle method
// that satisfy fasthttp.RequestHandler interface.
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

// Handle wraps fasthttp.RequestHandler and recovers from caught panics.
func (h *Handler) Handle(handler fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		parentCtx := GetContext(ctx)
		created := sentry.SpanFromContext(parentCtx) == nil
		previous, _ := ctx.UserValue(contextKey{}).(*storedContext)
		if previous != nil && !previous.active {
			previous.cancel()
			parentCtx = context.Background()
			created = true
		}
		requestCtx, cancel := context.WithCancel(parentCtx)
		storedCtx := &storedContext{ctx: requestCtx, cancel: cancel, active: true}
		ctx.SetUserValue(contextKey{}, storedCtx)
		defer func() {
			storedCtx.active = false
			if previous != nil && previous.active {
				ctx.SetUserValue(contextKey{}, previous)
			}
		}()
		defer func() {
			if ctx.LastTimeoutErrorResponse() != nil {
				cancel()
			}
		}()
		requestCtx, scope := sentry.WithScope(requestCtx)

		sentry.ClientFromContext(requestCtx).SetSDKIdentifier(sdkIdentifier)

		r := convert(ctx)

		options := []sentry.SpanOption{
			sentry.ContinueFromRequest(r),
			sentry.WithOpName("http.server"),
			sentry.WithTransactionSource(sentry.SourceURL),
			sentry.WithSpanOrigin(sentry.SpanOriginFastHTTP),
		}

		var transaction *sentry.Span
		var repanicked bool
		if created {
			requestCtx, transaction = sentry.StartSpan(
				requestCtx,
				fmt.Sprintf("%s %s", r.Method, string(ctx.Path())),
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
				status := ctx.Response.StatusCode()
				transaction.Status = sentry.HTTPtoSpanStatus(status)
				transaction.SetData("http.response.status_code", status)
				transaction.Finish()
			}()
		}
		storedCtx.ctx = requestCtx

		scope.SetRequest(r)
		scope.SetRequestBody(bytes.Clone(ctx.Request.Body()))
		defer h.recoverWithSentry(requestCtx, cancel, &repanicked)

		handler(ctx)
	}
}

func (h *Handler) recoverWithSentry(requestCtx context.Context, cancel context.CancelFunc, repanicked *bool) {
	if err := recover(); err != nil {
		eventID := sentry.Recover(requestCtx, err, sentry.WithMechanism(sentry.SpanOriginFastHTTP, false))
		if eventID != "" && h.waitForDelivery {
			util.FlushWithTimeout(sentry.ClientFromContext(requestCtx), h.timeout)
		}
		if h.repanic {
			*repanicked = true
			cancel()
			panic(err)
		}
	}
}

// GetContext retrieves the request context from fasthttp.RequestCtx.
func GetContext(ctx *fasthttp.RequestCtx) context.Context {
	if storedCtx, ok := ctx.UserValue(contextKey{}).(*storedContext); ok {
		return storedCtx.ctx
	}
	if requestCtx, ok := ctx.UserValue(contextKey{}).(context.Context); ok {
		return requestCtx
	}
	return context.Background()
}

// SetContext attaches a request context to fasthttp.RequestCtx.
func SetContext(requestCtx context.Context, ctx *fasthttp.RequestCtx) {
	if storedCtx, ok := ctx.UserValue(contextKey{}).(*storedContext); ok {
		if storedCtx.active {
			storedCtx.ctx = requestCtx
			return
		}
		storedCtx.cancel()
	}
	ctx.SetUserValue(contextKey{}, requestCtx)
}

func convert(ctx *fasthttp.RequestCtx) *http.Request {
	defer func() {
		if err := recover(); err != nil {
			debuglog.Printf("%v", err)
		}
	}()

	r := new(http.Request)

	r.Method = string(ctx.Method())

	uri := ctx.URI()
	r.URL = &url.URL{Path: string(uri.Path())}
	r.URL.RawQuery = string(uri.QueryString())

	if parsedURL, err := url.Parse(fmt.Sprintf("%s://%s%s", uri.Scheme(), uri.Host(), uri.Path())); err == nil {
		r.URL = parsedURL
		r.URL.RawQuery = string(uri.QueryString())
	}

	host := string(ctx.Host())
	r.Host = host

	// Headers
	r.Header = make(http.Header)
	r.Header.Add("Host", host)
	for key, value := range ctx.Request.Header.All() {
		r.Header.Add(string(key), string(value))
	}

	// Cookies
	for key, value := range ctx.Request.Header.Cookies() {
		r.AddCookie(&http.Cookie{Name: string(key), Value: string(value)}) //nolint:gosec // G124: mirrors an inbound request cookie.
	}

	r.RemoteAddr = ctx.RemoteAddr().String()

	return r
}

package sentrygin

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/util"
	"github.com/gin-gonic/gin"
)

const (
	// sdkIdentifier is the identifier of the Gin SDK.
	sdkIdentifier = "sentry.go.gin"
)

type handler struct {
	repanic         bool
	waitForDelivery bool
	timeout         time.Duration
}

type Options struct {
	// Repanic configures whether Sentry should repanic after recovery, in most cases it should be set to true,
	// as gin.Default includes it's own Recovery middleware what handles http responses.
	Repanic bool
	// WaitForDelivery configures whether you want to block the request before moving forward with the response.
	// Because Gin's default Recovery handler doesn't restart the application,
	// it's safe to either skip this option or set it to false.
	WaitForDelivery bool
	// Timeout for the event delivery requests.
	Timeout time.Duration
}

// New returns a function that satisfies gin.HandlerFunc interface
// It can be used with Use() methods.
func New(options Options) gin.HandlerFunc {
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
func GetContext(c *gin.Context) context.Context {
	return c.Request.Context()
}

func (h *handler) handle(c *gin.Context) {
	created := sentry.SpanFromContext(c.Request.Context()) == nil
	ctx, scope := sentry.WithScope(c.Request.Context())

	sentry.ClientFromContext(ctx).SetSDKIdentifier(sdkIdentifier)

	transactionName := c.Request.URL.Path
	transactionSource := sentry.SourceURL

	if fp := c.FullPath(); fp != "" {
		transactionName = fp
		transactionSource = sentry.SourceRoute
	}

	options := []sentry.SpanOption{
		sentry.ContinueFromRequest(c.Request),
		sentry.WithOpName("http.server"),
		sentry.WithTransactionSource(transactionSource),
		sentry.WithSpanOrigin(sentry.SpanOriginGin),
	}

	var transaction *sentry.Span
	var repanicked bool

	if created {
		ctx, transaction = sentry.StartSpan(
			ctx,
			fmt.Sprintf("%s %s", c.Request.Method, transactionName),
			options...,
		)
		transaction.SetData("http.request.method", c.Request.Method)
		defer func() {
			if repanicked {
				// Code outside this middleware decides the response, if there is one.
				transaction.Status = sentry.SpanStatusInternalError
				transaction.Finish()
				return
			}
			status := c.Writer.Status()
			transaction.Status = sentry.HTTPtoSpanStatus(status)
			transaction.SetData("http.response.status_code", status)
			transaction.Finish()
		}()
	}

	c.Request = c.Request.WithContext(ctx)
	scope.SetRequest(c.Request)
	defer h.recoverWithSentry(c.Request, &repanicked)

	c.Next()
}

func (h *handler) recoverWithSentry(r *http.Request, repanicked *bool) {
	if err := recover(); err != nil {
		// Let net/http abort the connection. Like net/http, don't match wrapped errors.
		if err == http.ErrAbortHandler {
			panic(err)
		}
		if !isBrokenPipeError(err) {
			ctx := r.Context()
			eventID := sentry.Recover(ctx, err, sentry.WithMechanism(sentry.SpanOriginGin, false))
			if eventID != "" && h.waitForDelivery {
				util.FlushWithTimeout(sentry.ClientFromContext(ctx), h.timeout)
			}
		}
		if h.repanic {
			*repanicked = true
			panic(err)
		}
	}
}

// Check for a broken connection, as this is what Gin does already.
func isBrokenPipeError(err any) bool {
	if netErr, ok := err.(*net.OpError); ok {
		if sysErr, ok := netErr.Err.(*os.SyscallError); ok {
			if strings.Contains(strings.ToLower(sysErr.Error()), "broken pipe") ||
				strings.Contains(strings.ToLower(sysErr.Error()), "connection reset by peer") {
				return true
			}
		}
	}
	return false
}

// SPDX-License-Identifier: Apache-2.0
// Part of this code is derived from [github.com/johnbellone/grpc-middleware-sentry], licensed under the Apache 2.0 License.

package sentrygrpc

import (
	"context"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/attribute"
	"github.com/getsentry/sentry-go/internal/util"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	sdkIdentifier              = "sentry.go.grpc"
	defaultServerOperationName = "rpc.server"
	internalServerErrorMessage = "internal server error"
)

type ServerOptions struct {
	// Repanic determines whether the application should re-panic after recovery.
	Repanic bool

	// WaitForDelivery determines if the interceptor should block until events are sent to Sentry.
	WaitForDelivery bool

	// Timeout sets the maximum duration for Sentry event delivery.
	Timeout time.Duration
}

func (o *ServerOptions) setDefaults() {
	if o.Timeout == 0 {
		o.Timeout = sentry.DefaultFlushTimeout
	}
}

func recoverWithSentry(ctx context.Context, o ServerOptions, onRecover func()) {
	if r := recover(); r != nil {
		eventID := sentry.Recover(ctx, r)

		if onRecover != nil {
			onRecover()
		}

		if eventID != "" && o.WaitForDelivery {
			util.FlushWithTimeout(sentry.ClientFromContext(ctx), o.Timeout)
		}

		if o.Repanic {
			panic(r)
		}
	}
}

func traceHeadersFromContext(ctx context.Context) (metadata.MD, string, string) {
	md, _ := metadata.FromIncomingContext(ctx)
	return md, getFirstHeader(md, sentry.SentryTraceHeader), strings.Join(md.Get(sentry.SentryBaggageHeader), ",")
}

func startServerTransaction(ctx context.Context, fullMethod string) (context.Context, *sentry.Span, bool) {
	owned := sentry.SpanFromContext(ctx) == nil
	ctx, scope := sentry.WithScope(ctx)
	client := sentry.ClientFromContext(ctx)
	client.SetSDKIdentifier(sdkIdentifier)

	md, sentryTraceHeader, sentryBaggageHeader := traceHeadersFromContext(ctx)
	name, service, method := parseGRPCMethod(fullMethod)

	setScopeMetadata(scope, client, name, md)

	var transaction *sentry.Span
	if owned {
		attrs := []attribute.Builder{attribute.String("rpc.system", "grpc")}
		if service != "" {
			attrs = append(attrs, attribute.String("rpc.service", service))
		}
		if method != "" {
			attrs = append(attrs, attribute.String("rpc.method", method))
		}
		ctx, transaction = sentry.StartSpan(
			ctx,
			name,
			sentry.ContinueFromHeaders(sentryTraceHeader, sentryBaggageHeader),
			sentry.WithOpName(defaultServerOperationName),
			sentry.WithTransactionSource(sentry.SourceRoute),
			sentry.WithSpanOrigin(sentry.SpanOriginGrpc),
			sentry.WithSpanAttributes(attrs...),
		)
	}

	return ctx, transaction, owned
}

func setRPCStatus(span *sentry.Span, err error) {
	code := grpcStatusCode(err)
	span.SetStatus(toSpanStatus(code))
	span.SetAttributes(attribute.Int("rpc.grpc.status_code", int(code)))
}

func grpcStatusCode(err error) codes.Code {
	if err == nil {
		return codes.OK
	}

	if s, ok := status.FromError(err); ok {
		return s.Code()
	}

	return status.FromContextError(err).Code()
}

func UnaryServerInterceptor(opts ServerOptions) grpc.UnaryServerInterceptor {
	opts.setDefaults()

	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		ctx, transaction, owned := startServerTransaction(ctx, info.FullMethod)
		if owned {
			defer func() {
				setRPCStatus(transaction, err)
				transaction.End()
			}()
		}

		defer recoverWithSentry(ctx, opts, func() {
			err = status.Error(codes.Internal, internalServerErrorMessage)
		})

		resp, err = handler(ctx, req)

		return resp, err
	}
}

// StreamServerInterceptor provides Sentry integration for streaming gRPC calls.
func StreamServerInterceptor(opts ServerOptions) grpc.StreamServerInterceptor {
	opts.setDefaults()
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		ctx, transaction, owned := startServerTransaction(ss.Context(), info.FullMethod)
		if owned {
			defer func() {
				setRPCStatus(transaction, err)
				transaction.End()
			}()
		}

		stream := wrapServerStream(ctx, ss)

		defer recoverWithSentry(ctx, opts, func() {
			err = status.Error(codes.Internal, internalServerErrorMessage)
		})

		err = handler(srv, stream)

		return err
	}
}

func getFirstHeader(md metadata.MD, key string) string {
	if values := md.Get(key); len(values) > 0 {
		return values[0]
	}
	return ""
}

func setScopeMetadata(scope *sentry.Scope, client *sentry.Client, method string, md metadata.MD) {
	scope.SetContext("grpc", sentry.Context{
		"method":   method,
		"metadata": metadataToContext(client, md),
	})
}

func filterMetadataCookies(dc sentry.DataCollection, key string, values []string) (string, bool) {
	var cookies string
	if strings.EqualFold(key, "set-cookie") {
		cookies = dc.FilterSetCookies(values)
	} else {
		cookies = dc.FilterCookies(values)
	}
	return cookies, cookies != ""
}

func metadataToContext(client *sentry.Client, md metadata.MD) map[string]any {
	if len(md) == 0 {
		return nil
	}

	dc := client.GetDataCollection()
	raw := make(map[string]string, len(md))
	for key, values := range md {
		if len(values) == 0 {
			continue
		}

		value := strings.Join(values, ",")
		if strings.EqualFold(key, "cookie") || strings.EqualFold(key, "set-cookie") {
			var ok bool
			value, ok = filterMetadataCookies(dc, key, values)
			if !ok {
				continue
			}
		}

		raw[key] = value
	}
	filtered := dc.FilterRequestHeaders(raw)
	if len(filtered) == 0 {
		return nil
	}
	ctx := make(map[string]any, len(filtered))
	for key, value := range filtered {
		ctx[key] = value
	}
	return ctx
}

// parseGRPCMethod parses a gRPC full method name and returns the span name, service, and method components.
//
// It expects the format "/service/method" and parsing is compatible with:
// https://github.com/grpc/grpc-go/blob/v1.79.3/internal/grpcutil/method.go#L28
//
// Returns the original string as name and empty service/method if the format is invalid.
func parseGRPCMethod(fullMethod string) (name, service, method string) {
	if !strings.HasPrefix(fullMethod, "/") {
		return fullMethod, "", ""
	}
	name = fullMethod[1:]
	pos := strings.Index(name, "/")
	if pos < 0 {
		return name, "", ""
	}
	return name, name[:pos], name[pos+1:]
}

// wrapServerStream wraps a grpc.ServerStream, allowing you to inject a custom context.
func wrapServerStream(ctx context.Context, ss grpc.ServerStream) grpc.ServerStream {
	return &wrappedServerStream{ServerStream: ss, ctx: ctx}
}

// wrappedServerStream is a wrapper around grpc.ServerStream that overrides the Context method.
type wrappedServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

// Context returns the custom context for the stream.
func (w *wrappedServerStream) Context() context.Context {
	return w.ctx
}

var codeToSpanStatus = map[codes.Code]sentry.SpanStatus{
	codes.OK:                 sentry.SpanStatusOK,
	codes.Canceled:           sentry.SpanStatusCanceled,
	codes.Unknown:            sentry.SpanStatusUnknown,
	codes.InvalidArgument:    sentry.SpanStatusInvalidArgument,
	codes.DeadlineExceeded:   sentry.SpanStatusDeadlineExceeded,
	codes.NotFound:           sentry.SpanStatusNotFound,
	codes.AlreadyExists:      sentry.SpanStatusAlreadyExists,
	codes.PermissionDenied:   sentry.SpanStatusPermissionDenied,
	codes.ResourceExhausted:  sentry.SpanStatusResourceExhausted,
	codes.FailedPrecondition: sentry.SpanStatusFailedPrecondition,
	codes.Aborted:            sentry.SpanStatusAborted,
	codes.OutOfRange:         sentry.SpanStatusOutOfRange,
	codes.Unimplemented:      sentry.SpanStatusUnimplemented,
	codes.Internal:           sentry.SpanStatusInternalError,
	codes.Unavailable:        sentry.SpanStatusUnavailable,
	codes.DataLoss:           sentry.SpanStatusDataLoss,
	codes.Unauthenticated:    sentry.SpanStatusUnauthenticated,
}

func toSpanStatus(code codes.Code) sentry.SpanStatus {
	if spanStatus, ok := codeToSpanStatus[code]; ok {
		return spanStatus
	}
	return sentry.SpanStatusUndefined
}

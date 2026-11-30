package common

import (
	"context"

	"github.com/getsentry/sentry-go"
	"go.opentelemetry.io/otel/trace"
)

// ResolveTraceContextWithSampling returns Sentry IDs and the active OTel span's sampling decision.
func ResolveTraceContextWithSampling(ctx context.Context) (sentry.TraceID, sentry.SpanID, sentry.Sampled, bool) {
	if ctx == nil {
		return sentry.TraceID{}, sentry.SpanID{}, sentry.SampledUndefined, false
	}

	otelSpanContext := trace.SpanContextFromContext(ctx)
	if !otelSpanContext.IsValid() {
		return sentry.TraceID{}, sentry.SpanID{}, sentry.SampledUndefined, false
	}

	sampled := sentry.SampledFalse
	if otelSpanContext.IsSampled() {
		sampled = sentry.SampledTrue
	}
	return sentry.TraceID(otelSpanContext.TraceID()), sentry.SpanID(otelSpanContext.SpanID()), sampled, true
}

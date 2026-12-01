package sentry

import (
	"context"

	"github.com/getsentry/sentry-go/attribute"
)

// A SamplingContext is passed to a TracesSampler to determine a sampling
// decision.
type SamplingContext struct {
	// Context is the context the root span is started with.
	Context context.Context
	// Name is the name of the root span.
	Name string
	// Attributes are the attributes the root span is started with, including
	// "sentry.op", "sentry.origin" and "sentry.segment.name.source".
	Attributes map[string]attribute.Value
	// ParentSampled is the sampling decision of the remote parent span.
	ParentSampled Sampled
	// ParentSampleRate is the sample rate used by the parent transaction.
	ParentSampleRate *float64
}

// A TracesSampler returns the sample rate for a root span. To keep a
// continued trace complete, return ParentSampleRate when it is set.
type TracesSampler func(ctx SamplingContext) float64

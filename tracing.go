package sentry

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getsentry/sentry-go/attribute"
	"github.com/getsentry/sentry-go/internal/debuglog"
	"github.com/getsentry/sentry-go/report"
)

const (
	SentryTraceHeader   = "sentry-trace"
	SentryBaggageHeader = "baggage"
	TraceparentHeader   = "traceparent"
)

// SpanOrigin indicates what created a trace or a span. See: https://develop.sentry.dev/sdk/performance/trace-origin/
type SpanOrigin string

const (
	SpanOriginManual   = "manual"
	SpanOriginEcho     = "auto.http.echo"
	SpanOriginFastHTTP = "auto.http.fasthttp"
	SpanOriginFiber    = "auto.http.fiber"
	SpanOriginGin      = "auto.http.gin"
	SpanOriginStdLib   = "auto.http.stdlib"
	SpanOriginIris     = "auto.http.iris"
	SpanOriginNegroni  = "auto.http.negroni"
	SpanOriginGrpc     = "auto.rpc.grpc"
)

// A Span is the building block of a Sentry transaction. Spans build up a tree
// structure of timed operations. The span tree makes up a transaction event
// that is sent to Sentry when the root span is finished.
//
// Spans must be started with StartSpan. Their methods are safe for concurrent
// use and do nothing on a nil span.
type Span struct {
	// Set when the span starts and not changed after.
	traceID      TraceID
	spanID       SpanID
	parentSpanID SpanID
	startTime    time.Time
	// ctx is the context where the span was started. Always non-nil.
	ctx context.Context
	// parent refers to the immediate local parent span. A remote parent span is
	// only referenced by setting parentSpanID.
	parent *Span
	// recorder stores all spans in a transaction. Guaranteed to be non-nil.
	recorder *spanRecorder
	// explicitSampled is a flag for configuring sampling by using `WithSpanSampled` option.
	explicitSampled Sampled

	// mu protects the fields below.
	mu         sync.RWMutex
	name       string
	op         string
	status     SpanStatus
	origin     SpanOrigin
	source     TransactionSource
	attributes []attribute.Builder
	// endTime is zero until the span ends; a span that ended ignores writes.
	endTime time.Time
	sampled Sampled
	// sample rate the span was sampled with.
	sampleRate float64
	// Dynamic Sampling context
	dynamicSamplingContext DynamicSamplingContext
}

// TraceParentContext describes the context of a (remote) parent span.
//
// The context is normally extracted from a received "sentry-trace" header and
// used to initialize a new transaction.
//
// Note: the name might be not the best one. It was taken mostly to stay aligned
// with other SDKs, and it alludes to W3C "traceparent" header (https://www.w3.org/TR/trace-context/),
// which serves a similar purpose to "sentry-trace". We should eventually consider
// making this type internal-only and give it a better name.
type TraceParentContext struct {
	TraceID      TraceID
	ParentSpanID SpanID
	Sampled      Sampled
}

// StartSpan starts a span and returns a context carrying it. The span is a
// child of the span carried by ctx, if any. For a root span, name is the
// transaction name; for a child span, it is the description.
//
// Caller should call the End method on the span to mark its end. Ending a
// root span sends the span and all of its children, recursively, as a
// transaction to Sentry.
func StartSpan(ctx context.Context, name string, options ...SpanOption) (context.Context, *Span) {
	parent, hasParent := ctx.Value(spanContextKey{}).(*Span)
	client := ClientFromContext(ctx)
	var span Span
	span = Span{
		// defaults
		startTime: time.Now(),
		sampled:   SampledUndefined,
		origin:    SpanOriginManual,
		name:      name,

		ctx:    context.WithValue(ctx, spanContextKey{}, &span),
		parent: parent,
	}

	rand.Read(span.spanID[:])

	if hasParent {
		span.traceID = parent.traceID
		span.parentSpanID = parent.spanID
	} else {
		// Only set the Source if this is a transaction
		span.source = SourceCustom

		// Implementation note:
		//
		// While math/rand is ~2x faster than crypto/rand (exact
		// difference depends on hardware / OS), crypto/rand is probably
		// fast enough and a safer choice.
		//
		// For reference, OpenTelemetry [1] uses crypto/rand to seed
		// math/rand. AFAICT this approach does not preserve the
		// properties from crypto/rand that make it suitable for
		// cryptography. While it might be debatable whether those
		// properties are important for us here, again, we're taking the
		// safer path.
		//
		// See [2a] & [2b] for a discussion of some of the properties we
		// obtain by using crypto/rand and [3a] & [3b] for why we avoid
		// math/rand.
		//
		// Because the math/rand seed has only 64 bits (int64), if the
		// first thing we do after seeding an RNG is to read in a random
		// TraceID, there are only 2^64 possible values. Compared to
		// UUID v4 that have 122 random bits, there is a much greater
		// chance of collision [4a] & [4b].
		//
		// [1]:  https://github.com/open-telemetry/opentelemetry-go/blob/958041ddf619a128/sdk/trace/trace.go#L25-L31
		// [2a]: https://security.stackexchange.com/q/120352/246345
		// [2b]: https://security.stackexchange.com/a/120365/246345
		// [3a]: https://github.com/golang/go/issues/11871#issuecomment-126333686
		// [3b]: https://github.com/golang/go/issues/11871#issuecomment-126357889
		// [4a]: https://en.wikipedia.org/wiki/Universally_unique_identifier#Collisions
		// [4b]: https://www.wolframalpha.com/input/?i=sqrt%282*2%5E64*ln%281%2F%281-0.5%29%29%29
		rand.Read(span.traceID[:])
		if scope := ScopeFromContext(ctx); scope != nil && scope != GlobalScope() {
			// Only a trace continued from upstream is joined; otherwise the root is the head.
			if propagation := scope.propagationContextSnapshot(); propagation.ParentSpanID != zeroSpanID {
				span.continueTrace(propagation)
			}
		}
	}

	// Apply options to override defaults.
	for _, option := range options {
		option.applySpan(&span)
	}

	span.sampled = span.sample(ctx, client)

	if hasParent {
		span.recorder = parent.spanRecorder()
	} else {
		span.recorder = newSpanRecorder(client)
	}

	span.recorder.record(&span)

	if scope := ScopeFromContext(ctx); scope != nil && !hasParent && span.clientOptions(client).tracingEnabled() {
		scope.keepSamplingDecision(span.traceID, span.sampled, span.sampleRate, span.dynamicSamplingContext)
	}

	return span.ctx, &span
}

// continueTrace makes a root span part of the trace described by propagation.
func (s *Span) continueTrace(propagation PropagationContext) {
	s.traceID = propagation.TraceID
	s.parentSpanID = propagation.ParentSpanID
	s.sampled = propagation.Sampled
	s.dynamicSamplingContext = propagation.DynamicSamplingContext
}

// End ends the span. Ending the root of a span tree sends the tree to Sentry as
// a transaction. Only the first call has an effect.
func (s *Span) End(options ...SpanEndOption) {
	if s == nil || s.recorder == nil {
		return
	}
	var end time.Time
	for _, option := range options {
		// A type switch, not a dynamic call: the argument of an interface
		// method call escapes, which would move end to the heap.
		if option, ok := option.(endTimeOption); ok {
			end = time.Time(option)
		}
	}
	s.mu.Lock()
	if !s.endTime.IsZero() {
		s.mu.Unlock()
		return
	}
	if end.IsZero() {
		end = monotonicTimeSince(s.startTime)
	}
	s.endTime = end
	s.mu.Unlock()
	if s.parent == nil {
		s.sendTransaction()
	}
}

// Finish is the same as End without options.
func (s *Span) Finish() { s.End() }

// Context returns the context containing the span.
func (s *Span) Context() context.Context {
	if s == nil || s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// detached returns the span as a transaction carries it.
func (s *Span) detached() *TransactionSpan {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &TransactionSpan{
		TraceID:      s.traceID,
		SpanID:       s.spanID,
		ParentSpanID: s.parentSpanID,
		Op:           s.op,
		Description:  s.name,
		Status:       cmp.Or(s.status, SpanStatusOK),
		StartTime:    s.startTime,
		EndTime:      s.endTime,
		Data:         s.data(),
		Origin:       s.origin,
	}
}

// data returns the attributes as the data of a transaction payload.
func (s *Span) data() map[string]any {
	if len(s.attributes) == 0 {
		return nil
	}
	data := make(map[string]any, len(s.attributes))
	for _, attr := range s.attributes {
		data[attr.Key] = attributeData(attr.Value)
	}
	return data
}

// TraceID returns the ID of the trace the span belongs to.
func (s *Span) TraceID() TraceID {
	if s == nil {
		return TraceID{}
	}
	return s.traceID
}

// SpanID returns the ID of the span.
func (s *Span) SpanID() SpanID {
	if s == nil {
		return SpanID{}
	}
	return s.spanID
}

// SetName sets the name of the span.
func (s *Span) SetName(name string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endTime.IsZero() {
		s.name = name
	}
}

// SetStatus sets the status of the span.
func (s *Span) SetStatus(status SpanStatus) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endTime.IsZero() {
		s.status = status
	}
}

// SetAttributes sets attributes on the span. An attribute replaces an earlier
// one with the same key.
func (s *Span) SetAttributes(attrs ...attribute.Builder) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.endTime.IsZero() {
		s.setAttributes(attrs)
	}
}

// The keys of the attributes that set the operation, the origin and, on a
// root span, the source of the name.
const (
	attributeOp     = "sentry.op"
	attributeOrigin = "sentry.origin"
	attributeSource = "sentry.segment.name.source"
)

func (s *Span) setAttributes(attrs []attribute.Builder) {
	for _, attr := range attrs {
		reserved := attr.Key == attributeOp || attr.Key == attributeOrigin || attr.Key == attributeSource
		switch {
		case attr.Value.Type() == attribute.INVALID, reserved && attr.Value.Type() != attribute.STRING:
			debuglog.Printf("invalid attribute: %v", attr)
		case attr.Key == attributeOp:
			s.op = attr.Value.AsString()
		case attr.Key == attributeOrigin:
			s.origin = SpanOrigin(attr.Value.AsString())
		case attr.Key == attributeSource:
			if s.parent == nil {
				s.source = TransactionSource(attr.Value.AsString())
			}
		default:
			s.setAttribute(attr)
		}
	}
}

func (s *Span) setAttribute(attr attribute.Builder) {
	for i := range s.attributes {
		if s.attributes[i].Key == attr.Key {
			s.attributes[i].Value = attr.Value
			return
		}
	}
	if s.attributes == nil {
		// One allocation holds the few attributes most spans carry.
		s.attributes = make([]attribute.Builder, 0, 4)
	}
	s.attributes = append(s.attributes, attr)
}

// attributeData returns the value as transaction data. An integer is an int
// where it fits, which is the type the integrations have always set.
func attributeData(value attribute.Value) any {
	if value.Type() == attribute.INT64 {
		if i := value.AsInt64(); int64(int(i)) == i {
			return int(i)
		}
	}
	return value.AsInterface()
}

// IsTransaction checks if the given span is a transaction.
func (s *Span) IsTransaction() bool {
	return s != nil && s.parent == nil
}

// GetTransaction returns the transaction that contains this span.
//
// For transaction spans it returns itself. For spans that were created manually
// the method returns "nil".
func (s *Span) GetTransaction() *Span {
	if s == nil {
		return nil
	}
	spanRecorder := s.spanRecorder()
	if spanRecorder == nil {
		// This probably means that the Span was created manually (not via
		// StartSpan).
		// Return "nil" to indicate that it's not a normal situation.
		return nil
	}
	recorderRoot := spanRecorder.root()
	if recorderRoot == nil {
		// Same as above: manually created Span.
		return nil
	}
	return recorderRoot
}

// TODO(tracing): maybe add shortcuts to get/set transaction name. Right now the
// transaction name is in the Scope, as it has existed there historically, prior
// to tracing.
//
// See Scope.Transaction() and Scope.SetTransaction().
//
// func (s *Span) TransactionName() string
// func (s *Span) SetTransactionName(name string)

// ToSentryTrace returns the serialized TraceParentContext from a transaction/span.
// Use this function to propagate the TraceParentContext to a downstream SDK,
// either as the value of the "sentry-trace" HTTP header, or as an html "sentry-trace" meta tag.
func (s *Span) ToSentryTrace() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return formatSentryTrace(s.traceID, s.spanID, s.sampled)
}

func formatSentryTrace(traceID TraceID, spanID SpanID, sampled Sampled) string {
	header := fmt.Sprintf("%s-%s", traceID, spanID)
	switch sampled {
	case SampledTrue:
		header += "-1"
	case SampledFalse:
		header += "-0"
	}
	return header
}

// ToTraceparent returns the W3C traceparent header value for the span.
func (s *Span) ToTraceparent() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return formatTraceparent(s.traceID, s.spanID, s.sampled)
}

func formatTraceparent(traceID TraceID, spanID SpanID, sampled Sampled) string {
	flags := "00"
	if sampled == SampledTrue {
		flags = "01"
	}
	return fmt.Sprintf("00-%s-%s-%s", traceID, spanID, flags)
}

// ToBaggage returns the serialized DynamicSamplingContext from a transaction.
// Use this function to propagate the DynamicSamplingContext to a downstream SDK,
// either as the value of the "baggage" HTTP header, or as an html "baggage" meta tag.
func (s *Span) ToBaggage() string {
	return s.dynamicSamplingContextForPropagation().String()
}

// dynamicSamplingContextForPropagation returns a copy of the transaction's DSC,
// freezing it on first use.
func (s *Span) dynamicSamplingContextForPropagation() DynamicSamplingContext {
	t := s.GetTransaction()
	if t == nil {
		return DynamicSamplingContext{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.dynamicSamplingContext.IsFrozen() {
		dsc := dynamicSamplingContextFromTransaction(t, ClientFromContext(t.ctx))
		if scope := ScopeFromContext(t.ctx); scope != nil && dsc.IsFrozen() {
			dsc = scope.shareDynamicSamplingContext(t.traceID, dsc)
		}
		t.dynamicSamplingContext = dsc
	}
	return DynamicSamplingContext{
		Entries: maps.Clone(t.dynamicSamplingContext.Entries),
		Frozen:  t.dynamicSamplingContext.Frozen,
	}
}

// shouldIgnoreStatusCode checks if the transaction should be ignored based on HTTP status code.
func (s *Span) shouldIgnoreStatusCode(client *Client) bool {
	if !s.IsTransaction() {
		return false
	}

	ignoreStatusCodes := s.clientOptions(client).TraceIgnoreStatusCodes
	if len(ignoreStatusCodes) == 0 {
		return false
	}

	statusCode, found := 0, false
	s.mu.RLock()
	for _, attr := range s.attributes {
		if attr.Key == "http.response.status_code" && attr.Value.Type() == attribute.INT64 {
			statusCode, found = int(attr.Value.AsInt64()), true
		}
	}
	s.mu.RUnlock()
	if !found {
		return false
	}

	// Preserve the head sampling decision before a late status filter changes it.
	for _, ignoredRange := range ignoreStatusCodes {
		switch len(ignoredRange) {
		case 1:
			// Single status code
			if statusCode == ignoredRange[0] {
				s.dynamicSamplingContextForPropagation()
				s.mu.Lock()
				s.sampled = SampledFalse
				s.mu.Unlock()
				debuglog.Printf("dropping transaction with status code %v: found in TraceIgnoreStatusCodes", statusCode)
				return true
			}
		case 2:
			// Range of status codes [min, max]
			if ignoredRange[0] <= statusCode && statusCode <= ignoredRange[1] {
				s.dynamicSamplingContextForPropagation()
				s.mu.Lock()
				s.sampled = SampledFalse
				s.mu.Unlock()
				debuglog.Printf("dropping transaction with status code %v: found in TraceIgnoreStatusCodes range [%d, %d]", statusCode, ignoredRange[0], ignoredRange[1])
				return true
			}
		default:
			debuglog.Printf("incorrect TraceIgnoreStatusCodes format: %v", ignoredRange)
		}
	}

	return false
}

// sendTransaction sends an ended root span and its children as a transaction.
func (s *Span) sendTransaction() {
	client := ClientFromContext(s.ctx)
	if !client.IsEnabled() || !client.options.tracingEnabled() {
		return
	}
	if s.shouldIgnoreStatusCode(client) {
		return
	}

	if !s.sampled.Bool() {
		children := s.recorder.children()
		transactionDiscardCounts(uint64(len(children))).Record(client.reports, report.ReasonSampleRate)
		return
	}
	dsc := s.dynamicSamplingContextForPropagation()

	// TODO(tracing): add breadcrumbs
	// (see https://github.com/getsentry/sentry-python/blob/f6f3525f8812f609/sentry_sdk/tracing.py#L372)

	client.captureTransaction(s.ctx, s.toTransaction(), dsc.Entries)
}

// sentryTracePattern matches either
//
//	TRACE_ID - SPAN_ID
//	[[:xdigit:]]{32}-[[:xdigit:]]{16}
//
// or
//
//	TRACE_ID - SPAN_ID - SAMPLED
//	[[:xdigit:]]{32}-[[:xdigit:]]{16}-[01]
var sentryTracePattern = regexp.MustCompile(`^([[:xdigit:]]{32})-([[:xdigit:]]{16})(?:-([01]))?$`)

// updateFromSentryTrace parses a sentry-trace HTTP header (as returned by
// ToSentryTrace) and updates fields of the span. If the header cannot be
// recognized as valid, the span is left unchanged. The returned value indicates
// whether the span was updated.
func (s *Span) updateFromSentryTrace(header []byte) (updated bool) {
	m := sentryTracePattern.FindSubmatch(header)
	if m == nil {
		// no match
		return false
	}
	_, _ = hex.Decode(s.traceID[:], m[1])
	_, _ = hex.Decode(s.parentSpanID[:], m[2])
	if len(m[3]) != 0 {
		switch m[3][0] {
		case '0':
			s.sampled = SampledFalse
		case '1':
			s.sampled = SampledTrue
		}
	}
	return true
}

func (s *Span) clientOptions(client *Client) *ClientOptions {
	if client.IsEnabled() {
		return &client.options
	}
	return &ClientOptions{}
}

// sample decides whether the span is sampled. ctx is the context it is started with.
func (s *Span) sample(ctx context.Context, client *Client) Sampled {
	clientOptions := s.clientOptions(client)
	// Children inherit before consulting their caller's client configuration.
	if !s.IsTransaction() && s.parent != nil {
		s.parent.mu.RLock()
		defer s.parent.mu.RUnlock()
		s.sampleRate = s.parent.sampleRate
		return s.parent.sampled
	}
	// https://develop.sentry.dev/sdk/performance/#sampling
	// #1 tracing is not enabled.
	if !clientOptions.tracingEnabled() {
		debuglog.Printf("Dropping transaction: tracing is disabled")
		return s.sampled
	}

	// #2 explicit sampling decision via StartSpan options.
	if s.explicitSampled != SampledUndefined {
		debuglog.Printf("Using explicit sampling decision from StartSpan: %v", s.explicitSampled)
		switch s.explicitSampled {
		case SampledTrue:
			s.sampleRate = 1.0
		case SampledFalse:
			s.sampleRate = 0.0
		}
		return s.explicitSampled
	}

	// #3 use TracesSampler from ClientOptions.
	sampler := clientOptions.TracesSampler
	parentSampled := SampledUndefined
	if s.parentSpanID != zeroSpanID {
		parentSampled = s.sampled
	}
	var parentSampleRate *float64
	if rateStr, ok := s.dynamicSamplingContext.Entries["sample_rate"]; ok {
		if rate, err := strconv.ParseFloat(rateStr, 64); err == nil {
			parentSampleRate = &rate
		}
	}
	if sampler != nil {
		tracesSamplerSampleRate := sampler(SamplingContext{
			Context:          ctx,
			Name:             s.name,
			Attributes:       s.samplingAttributes(),
			ParentSampled:    parentSampled,
			ParentSampleRate: parentSampleRate,
		})
		s.sampleRate = tracesSamplerSampleRate
		s.applyLocalSampleRate()
		if tracesSamplerSampleRate < 0.0 || tracesSamplerSampleRate > 1.0 {
			debuglog.Printf("Dropping transaction: Returned TracesSampler rate is out of range [0.0, 1.0]: %f", tracesSamplerSampleRate)
			return SampledFalse
		}
		if tracesSamplerSampleRate == 0.0 {
			debuglog.Printf("Dropping transaction: Returned TracesSampler rate is: %f", tracesSamplerSampleRate)
			return SampledFalse
		}

		if sampleRand(s.traceID, s.dynamicSamplingContext) < tracesSamplerSampleRate {
			return SampledTrue
		}
		debuglog.Printf("Dropping transaction: TracesSampler returned rate: %f", tracesSamplerSampleRate)

		return SampledFalse
	}

	// #4 inherit parent decision.
	if s.sampled != SampledUndefined {
		debuglog.Printf("Using sampling decision from parent: %v", s.sampled)
		switch s.sampled {
		case SampledTrue:
			s.sampleRate = 1.0
		case SampledFalse:
			s.sampleRate = 0.0
		}
		return s.sampled
	}

	// #5 use TracesSampleRate from ClientOptions.
	sampleRate := *clientOptions.TracesSampleRate
	s.sampleRate = sampleRate
	s.applyLocalSampleRate()
	if sampleRate < 0.0 || sampleRate > 1.0 {
		debuglog.Printf("Dropping transaction: TracesSampleRate out of range [0.0, 1.0]: %f", sampleRate)
		return SampledFalse
	}
	if sampleRate == 0.0 {
		debuglog.Printf("Dropping transaction: TracesSampleRate rate is: %f", sampleRate)
		return SampledFalse
	}

	if sampleRand(s.traceID, s.dynamicSamplingContext) < sampleRate {
		return SampledTrue
	}

	return SampledFalse
}

// samplingAttributes returns the attributes of a starting root span as a sampler sees them.
func (s *Span) samplingAttributes() map[string]attribute.Value {
	attrs := make(map[string]attribute.Value, len(s.attributes)+3)
	for _, attr := range s.attributes {
		attrs[attr.Key] = attr.Value
	}
	if s.op != "" {
		attrs[attributeOp] = attribute.StringValue(s.op)
	}
	attrs[attributeOrigin] = attribute.StringValue(string(s.origin))
	attrs[attributeSource] = attribute.StringValue(string(s.source))
	return attrs
}

// applyLocalSampleRate adds the rate of a sampling decision made by this SDK
// to a DSC inherited from upstream that has none, as is the case when the
// upstream SDK deferred the decision. An upstream rate is kept as is.
func (s *Span) applyLocalSampleRate() {
	entries := s.dynamicSamplingContext.Entries
	if len(entries) == 0 || s.sampleRate < 0 || s.sampleRate > 1 {
		return
	}
	if _, ok := entries["sample_rate"]; !ok {
		entries["sample_rate"] = strconv.FormatFloat(s.sampleRate, 'f', -1, 64)
	}
}

func (s *Span) toTransaction() *Transaction {
	// The children are copied before taking the root's lock, which trace
	// propagation on other goroutines waits for.
	children := s.recorder.children()
	finished := make([]*TransactionSpan, 0, len(children))
	for _, child := range children {
		child.mu.RLock()
		unfinished, op := child.endTime.IsZero(), child.op
		child.mu.RUnlock()
		if unfinished {
			debuglog.Printf("Dropped unfinished span: Op=%q TraceID=%s SpanID=%s", op, child.traceID, child.spanID)
			continue
		}
		finished = append(finished, child.detached())
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Make sure that the transaction source is valid
	transactionSource := s.source
	if !transactionSource.isValid() {
		transactionSource = SourceCustom
	}

	trace := s.traceContextLockFree()
	trace.Origin = s.origin
	return &Transaction{
		Name:      s.name,
		StartTime: s.startTime,
		EndTime:   s.endTime,
		Trace:     *trace,
		Spans:     finished,
		Contexts:  make(map[string]Context),
		TransactionInfo: &TransactionInfo{
			Source: transactionSource,
		},
	}
}

// traceContext returns a TraceContext snapshot for an active span.
func (s *Span) traceContext() *TraceContext {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.traceContextLockFree()
}

// traceContextLockFree is traceContext for a caller that holds the span's lock.
func (s *Span) traceContextLockFree() *TraceContext {
	trace := &TraceContext{
		TraceID:      s.traceID,
		SpanID:       s.spanID,
		ParentSpanID: s.parentSpanID,
		Op:           s.op,
		Data:         s.data(),
		Status:       cmp.Or(s.status, SpanStatusOK),
	}
	if s.parent != nil {
		// A child span carries its name as the description; a root's name is the transaction.
		trace.Description = s.name
	}
	return trace
}

// spanRecorder stores the span tree. Guaranteed to be non-nil.
func (s *Span) spanRecorder() *spanRecorder { return s.recorder }

// ParseTraceParentContext parses a sentry-trace header and builds a TraceParentContext from the
// parsed values. If the header was parsed correctly, the second returned argument
// ("valid") will be set to true, otherwise (e.g., empty or malformed header) it will
// be false.
func ParseTraceParentContext(header []byte) (traceParentContext TraceParentContext, valid bool) {
	s := Span{}
	updated := s.updateFromSentryTrace(header)
	if !updated {
		return TraceParentContext{}, false
	}
	return TraceParentContext{
		TraceID:      s.traceID,
		ParentSpanID: s.parentSpanID,
		Sampled:      s.sampled,
	}, true
}

// TraceID identifies a trace.
type TraceID [16]byte

func (id TraceID) Hex() []byte {
	b := make([]byte, hex.EncodedLen(len(id)))
	hex.Encode(b, id[:])
	return b
}

func (id TraceID) String() string {
	return string(id.Hex())
}

func (id TraceID) MarshalText() ([]byte, error) {
	return id.Hex(), nil
}

// SpanID identifies a span.
type SpanID [8]byte

func (id SpanID) Hex() []byte {
	b := make([]byte, hex.EncodedLen(len(id)))
	hex.Encode(b, id[:])
	return b
}

func (id SpanID) String() string {
	return string(id.Hex())
}

func (id SpanID) MarshalText() ([]byte, error) {
	return id.Hex(), nil
}

// Zero values of TraceID and SpanID used for comparisons.
var (
	zeroTraceID TraceID
	zeroSpanID  SpanID
)

// Contains information about how the name of the transaction was determined.
type TransactionSource string

const (
	SourceCustom    TransactionSource = "custom"
	SourceURL       TransactionSource = "url"
	SourceRoute     TransactionSource = "route"
	SourceView      TransactionSource = "view"
	SourceComponent TransactionSource = "component"
	SourceTask      TransactionSource = "task"
)

// A set of all valid transaction sources.
var allTransactionSources = map[TransactionSource]struct{}{
	SourceCustom:    {},
	SourceURL:       {},
	SourceRoute:     {},
	SourceView:      {},
	SourceComponent: {},
	SourceTask:      {},
}

// isValid returns 'true' if the given transaction source is a valid
// source as recognized by the envelope protocol:
// https://develop.sentry.dev/sdk/event-payloads/transaction/#transaction-annotations
func (ts TransactionSource) isValid() bool {
	_, found := allTransactionSources[ts]
	return found
}

// SpanStatus is the status of a span.
type SpanStatus uint8

// Implementation note:
//
// In Relay (ingestion), the SpanStatus type is an enum used as
// Annotated<SpanStatus> when embedded in structs, making it effectively
// Option<SpanStatus>. It means the status is either null or one of the known
// string values.
//
// In Snuba (search), the SpanStatus is stored as an uint8 and defaulted to 2
// ("unknown") when not set. It means that Discover searches for
// `transaction.status:unknown` return both transactions/spans with status
// `null` or `"unknown"`. Searches for `transaction.status:""` return nothing.
//
// With that in mind, a span whose status was never set is sent as "ok", but
// integrations may update the status automatically based on contextual
// information.

const (
	SpanStatusUndefined SpanStatus = iota
	SpanStatusOK
	SpanStatusCanceled
	SpanStatusUnknown
	SpanStatusInvalidArgument
	SpanStatusDeadlineExceeded
	SpanStatusNotFound
	SpanStatusAlreadyExists
	SpanStatusPermissionDenied
	SpanStatusResourceExhausted
	SpanStatusFailedPrecondition
	SpanStatusAborted
	SpanStatusOutOfRange
	SpanStatusUnimplemented
	SpanStatusInternalError
	SpanStatusUnavailable
	SpanStatusDataLoss
	SpanStatusUnauthenticated
	maxSpanStatus
)

var spanStatuses = [maxSpanStatus]string{
	"",
	"ok",
	"cancelled", // [sic]
	"unknown",
	"invalid_argument",
	"deadline_exceeded",
	"not_found",
	"already_exists",
	"permission_denied",
	"resource_exhausted",
	"failed_precondition",
	"aborted",
	"out_of_range",
	"unimplemented",
	"internal_error",
	"unavailable",
	"data_loss",
	"unauthenticated",
}

func (ss SpanStatus) String() string {
	if ss >= maxSpanStatus {
		return ""
	}
	return spanStatuses[ss]
}

func (ss SpanStatus) MarshalJSON() ([]byte, error) {
	s := ss.String()
	if s == "" {
		return []byte("null"), nil
	}
	return json.Marshal(s)
}

// A TraceContext carries information about an ongoing trace and is meant to be
// stored in Event.Contexts (as *TraceContext).
type TraceContext struct {
	TraceID      TraceID        `json:"trace_id"`
	SpanID       SpanID         `json:"span_id"`
	ParentSpanID SpanID         `json:"parent_span_id,omitzero"`
	Op           string         `json:"op,omitempty"`
	Description  string         `json:"description,omitempty"`
	Status       SpanStatus     `json:"status,omitempty"`
	Data         map[string]any `json:"data,omitempty"`
	Origin       SpanOrigin     `json:"origin,omitempty"`
}

func (tc TraceContext) Map() map[string]any {
	m := map[string]any{
		traceIDContextKey: tc.TraceID,
		spanIDContextKey:  tc.SpanID,
	}

	if tc.ParentSpanID != [8]byte{} {
		m["parent_span_id"] = tc.ParentSpanID
	}

	if tc.Op != "" {
		m["op"] = tc.Op
	}

	if tc.Description != "" {
		m["description"] = tc.Description
	}

	if tc.Status > 0 && tc.Status < maxSpanStatus {
		m["status"] = tc.Status
	}

	if len(tc.Data) > 0 {
		m["data"] = tc.Data
	}

	if tc.Origin != "" {
		m["origin"] = tc.Origin
	}

	return m
}

// Sampled signifies a sampling decision.
type Sampled int8

// The possible trace sampling decisions are: SampledFalse, SampledUndefined
// (default) and SampledTrue.
const (
	SampledFalse     Sampled = -1
	SampledUndefined Sampled = 0
	SampledTrue      Sampled = 1
)

func (s Sampled) String() string {
	switch s {
	case SampledFalse:
		return "SampledFalse"
	case SampledUndefined:
		return "SampledUndefined"
	case SampledTrue:
		return "SampledTrue"
	default:
		return fmt.Sprintf("SampledInvalid(%d)", s)
	}
}

// Bool returns true if the sample decision is SampledTrue, false otherwise.
func (s Sampled) Bool() bool {
	return s == SampledTrue
}

// A SpanOption configures a span when it starts.
type SpanOption interface{ applySpan(*Span) }

type spanOptionFunc func(s *Span)

func (f spanOptionFunc) applySpan(s *Span) { f(s) }

// WithOpName sets the operation name for a given span.
func WithOpName(name string) SpanOption {
	return spanOptionFunc(func(s *Span) {
		s.op = name
	})
}

// WithTransactionSource sets the source of the transaction name.
//
// Note: if the transaction source is not a valid source (as described
// by the spec https://develop.sentry.dev/sdk/event-payloads/transaction/#transaction-annotations),
// it will be corrected to "custom" eventually, before the transaction is sent.
func WithTransactionSource(source TransactionSource) SpanOption {
	return spanOptionFunc(func(s *Span) {
		s.source = source
	})
}

// WithSpanSampled updates the sampling flag for a given span.
func WithSpanSampled(sampled Sampled) SpanOption {
	return spanOptionFunc(func(s *Span) {
		s.explicitSampled = sampled
	})
}

// WithSpanOrigin sets the origin of the span.
func WithSpanOrigin(origin SpanOrigin) SpanOption {
	return spanOptionFunc(func(s *Span) {
		s.origin = origin
	})
}

// WithStartTime sets the time the span started at, instead of the time of the
// StartSpan call.
func WithStartTime(t time.Time) SpanOption {
	return spanOptionFunc(func(s *Span) {
		if !t.IsZero() {
			s.startTime = t
		}
	})
}

// A SpanEndOption configures how a span ends.
type SpanEndOption interface{ spanEndOption() }

type endTimeOption time.Time

func (endTimeOption) spanEndOption() {}

// WithEndTime sets the time the span ended at, instead of the time of the End
// call.
func WithEndTime(t time.Time) SpanEndOption { return endTimeOption(t) }

// ContinueFromHeaders returns a span option that continues a trace from the
// sentry-trace and baggage header values.
func ContinueFromHeaders(trace, baggage string) SpanOption {
	return spanOptionFunc(func(s *Span) {
		if s.parent != nil {
			return
		}
		propagation := NewPropagationContext()
		parsed, dsc, ok, _ := parseIncomingTrace(trace, baggage)
		if ok && shouldContinueTrace(ClientFromContext(s.ctx), dsc) {
			if !dscMatchesTrace(parsed, dsc) {
				dsc = DynamicSamplingContext{}
			}
			propagation.TraceID = parsed.TraceID
			propagation.ParentSpanID = parsed.ParentSpanID
			propagation.Sampled = parsed.Sampled
			propagation.DynamicSamplingContext = dsc
		}
		if scope := ScopeFromContext(s.ctx); scope != nil {
			scope.SetPropagationContext(propagation)
		}
		s.continueTrace(propagation)
	})
}

// ContinueFromRequest returns a span option that continues a trace from r's
// sentry-trace and baggage headers. All baggage header values are combined.
func ContinueFromRequest(r *http.Request) SpanOption {
	return ContinueFromHeaders(r.Header.Get(SentryTraceHeader), strings.Join(r.Header.Values(SentryBaggageHeader), ","))
}

// parseIncomingTrace preserves a valid sentry-trace even if baggage is
// malformed. Callers validate organization and trace identity before accepting DSC.
func parseIncomingTrace(traceHeader, baggageHeader string) (TraceParentContext, DynamicSamplingContext, bool, error) {
	trace, valid := ParseTraceParentContext([]byte(traceHeader))
	var dsc DynamicSamplingContext
	var err error
	if baggageHeader != "" {
		dsc, err = DynamicSamplingContextFromHeader([]byte(baggageHeader))
	}
	if !valid {
		return TraceParentContext{}, DynamicSamplingContext{}, false, err
	}
	if !dsc.HasEntries() {
		// The local root builds the DSC of a trace that arrives without one.
		return trace, DynamicSamplingContext{}, true, err
	}
	dsc.Frozen = true
	backfillSampleRand(trace, dsc)
	return trace, dsc, true, err
}

func dscMatchesTrace(trace TraceParentContext, dsc DynamicSamplingContext) bool {
	return dsc.Entries[traceIDContextKey] == "" || strings.EqualFold(dsc.Entries[traceIDContextKey], trace.TraceID.String())
}

// GetTraceparent returns the sentry-trace header value carried by ctx.
// The sentry-trace header is distinct from the W3C traceparent header,
// which can be obtained using `GetTraceparentW3C`.
func GetTraceparent(ctx context.Context) string {
	trace, _ := traceForPropagation(ctx, false)
	if trace.traceID == zeroTraceID || trace.spanID == zeroSpanID {
		return ""
	}
	return formatSentryTrace(trace.traceID, trace.spanID, trace.sampled)
}

// GetTraceparentW3C returns the W3C traceparent header value carried by ctx.
func GetTraceparentW3C(ctx context.Context) string {
	trace, _ := traceForPropagation(ctx, false)
	if trace.traceID == zeroTraceID || trace.spanID == zeroSpanID {
		return ""
	}
	return formatTraceparent(trace.traceID, trace.spanID, trace.sampled)
}

// GetBaggage returns the Sentry baggage header value carried by ctx.
func GetBaggage(ctx context.Context) string {
	_, dsc := traceForPropagation(ctx, true)
	return dsc.String()
}

func traceForPropagation(ctx context.Context, freezeDSC bool) (activeTrace, DynamicSamplingContext) {
	client := ClientFromContext(ctx)
	trace := activeTraceFromContexts(client, ctx)
	scope := ScopeFromContext(ctx)
	var propagation PropagationContext
	if scope != nil {
		scope.mu.Lock()
		if trace.traceID == zeroTraceID && trace.span == nil {
			applyStaticSamplingDecision(&scope.propagationContext, client)
		}
		propagation = scope.propagationContext
		scope.mu.Unlock()
		trace = trace.withScope(propagation)
	}
	if !freezeDSC || trace.traceID == zeroTraceID || trace.spanID == zeroSpanID {
		return trace, DynamicSamplingContext{}
	}
	if trace.propagation {
		propagation = scope.propagationContextForPropagation(client)
		return (activeTrace{}).withScope(propagation), propagation.DynamicSamplingContext
	}
	return trace, matchingDSC(trace.traceID.String(), propagation, SpanFromContext(ctx))
}

// spanContextKey is used to store span values in contexts.
type spanContextKey struct{}

// TransactionFromContext returns the root span of the current transaction. It
// returns nil if no transaction is tracked in the context.
func TransactionFromContext(ctx context.Context) *Span {
	if span := SpanFromContext(ctx); span != nil {
		return span.GetTransaction()
	}
	return nil
}

// SpanFromContext returns the last span stored in the context, or nil if no span
// is set on the context.
func SpanFromContext(ctx context.Context) *Span {
	if ctx == nil {
		return nil
	}
	if span, ok := ctx.Value(spanContextKey{}).(*Span); ok {
		return span
	}
	return nil
}

// HTTPtoSpanStatus converts an HTTP status code to a SpanStatus.
func HTTPtoSpanStatus(code int) SpanStatus {
	if code < http.StatusBadRequest {
		return SpanStatusOK
	}
	if http.StatusBadRequest <= code && code < http.StatusInternalServerError {
		switch code {
		case http.StatusForbidden:
			return SpanStatusPermissionDenied
		case http.StatusNotFound:
			return SpanStatusNotFound
		case http.StatusTooManyRequests:
			return SpanStatusResourceExhausted
		case http.StatusRequestEntityTooLarge:
			return SpanStatusFailedPrecondition
		case http.StatusUnauthorized:
			return SpanStatusUnauthenticated
		case http.StatusConflict:
			return SpanStatusAlreadyExists
		default:
			return SpanStatusInvalidArgument
		}
	}
	if http.StatusInternalServerError <= code && code < 600 {
		switch code {
		case http.StatusGatewayTimeout:
			return SpanStatusDeadlineExceeded
		case http.StatusNotImplemented:
			return SpanStatusUnimplemented
		case http.StatusServiceUnavailable:
			return SpanStatusUnavailable
		default:
			return SpanStatusInternalError
		}
	}
	return SpanStatusUnknown
}

func shouldContinueTrace(client *Client, dsc DynamicSamplingContext) bool {
	if !client.IsEnabled() {
		return true
	}

	var sdkOrgID uint64
	if client.dsn != nil {
		sdkOrgID = client.dsn.GetOrgID()
	}

	baggageOrgStr := dsc.Entries["org_id"]
	baggageOrgID := uint64(0)
	if baggageOrgStr != "" {
		baggageOrgID, _ = strconv.ParseUint(baggageOrgStr, 10, 64)
	}

	// we reject non-matching orgs regardless of strict mode
	if sdkOrgID != 0 && baggageOrgID != 0 && sdkOrgID != baggageOrgID {
		return false
	}

	// Strict continuation requires matching organizations when either is known.
	if client.options.StrictTraceContinuation {
		if sdkOrgID == 0 && baggageOrgID == 0 {
			return true
		}
		return sdkOrgID != 0 && baggageOrgID != 0 && sdkOrgID == baggageOrgID
	}

	return true
}

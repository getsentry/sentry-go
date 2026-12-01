package sentry

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go/attribute"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testExternalResolverFunc func(context.Context) (TraceID, SpanID, Sampled, bool)

func (resolver testExternalResolverFunc) ResolveTraceContext(ctx context.Context) (TraceID, SpanID, Sampled, bool) {
	return resolver(ctx)
}

func TraceIDFromHex(s string) TraceID {
	var id TraceID
	_, err := hex.Decode(id[:], []byte(s))
	if err != nil {
		panic(err)
	}
	return id
}

func SpanIDFromHex(s string) SpanID {
	var id SpanID
	_, err := hex.Decode(id[:], []byte(s))
	if err != nil {
		panic(err)
	}
	return id
}

func TestTransactionSpanMarshalJSON(t *testing.T) {
	s := &TransactionSpan{}
	testMarshalJSONOmitEmptyParentSpanID(t, s)
}

func TestSpanStatusMarshalJSON(t *testing.T) {
	tests := map[SpanStatus]string{
		SpanStatus(42):             `null`,
		SpanStatusUndefined:        `null`,
		SpanStatusOK:               `"ok"`,
		SpanStatusDeadlineExceeded: `"deadline_exceeded"`,
		SpanStatusCanceled:         `"cancelled"`,
	}
	for s, want := range tests {
		t.Run(fmt.Sprintf("SpanStatus(%d)", s), func(t *testing.T) {
			b, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			got := string(b)
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		})
	}
}

func TestTraceContextMarshalJSON(t *testing.T) {
	tc := &TraceContext{}
	testMarshalJSONOmitEmptyParentSpanID(t, tc)
}

func testMarshalJSONOmitEmptyParentSpanID(t *testing.T, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("parent_span_id")) {
		t.Fatalf("unwanted parent_span_id: %s", b)
	}
	id := reflect.ValueOf(SpanIDFromHex("c7b73e77a3734fee"))
	reflect.ValueOf(v).Elem().FieldByName("ParentSpanID").Set(id)
	b, err = json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("parent_span_id")) {
		t.Fatalf("missing parent_span_id: %s", b)
	}
}

func TestStartSpan(t *testing.T) {
	transport := &MockTransport{}
	ctx := NewTestContext(ClientOptions{
		TracesSampleRate: new(0.0),
		Transport:        transport,
	})
	op := "test.op"
	transaction := "Test Transaction"
	status := SpanStatusOK
	parentSpanID := SpanIDFromHex("f00db33f")
	sampled := SampledTrue
	startTime := time.Now()
	endTime := startTime.Add(3 * time.Second)
	spanCtx, span := StartSpan(ctx, transaction,
		WithOpName(op),
		WithStartTime(startTime),
		WithSpanAttributes(attribute.String("k", "v")),
		spanOptionFunc(func(s *Span) {
			s.parentSpanID = parentSpanID
			s.sampled = sampled
		}),
	)
	span.SetStatus(status)
	span.End(WithEndTime(endTime))

	if spanCtx != span.Context() {
		t.Error("StartSpan returned a context other than span.Context()")
	}
	SpanCheck{
		Sampled:     sampled,
		RecorderLen: 1,
	}.Check(t, span)

	transactions := transport.Transactions()
	if got := len(transactions); got != 1 {
		t.Fatalf("sent %d transactions, want 1", got)
	}
	want := &Transaction{
		Name: transaction,
		Trace: TraceContext{
			TraceID:      span.TraceID(),
			SpanID:       span.SpanID(),
			ParentSpanID: parentSpanID,
			Op:           op,
			Data:         map[string]any{"k": "v"},
			Status:       status,
			Origin:       SpanOriginManual,
		},
		Tags:      nil,
		EndTime:   endTime,
		StartTime: startTime,
		TransactionInfo: &TransactionInfo{
			Source: span.source,
		},
	}
	opts := cmp.Options{
		cmpopts.IgnoreFields(Transaction{},
			"EventID", "Platform", "Contexts",
			"Release", "Sdk", "ServerName",
		),
		cmpopts.EquateEmpty(),
	}
	if diff := cmp.Diff(want, transactions[0], opts); diff != "" {
		t.Fatalf("Transaction mismatch (-want +got):\n%s", diff)
	}
}

func TestSetAttributes(t *testing.T) {
	client, transport := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(1.0)})
	ctx, root := StartSpan(ContextWithClient(context.Background(), client), "root", WithSpanAttributes(attribute.Int("n", 1)))
	_, child := StartSpan(ctx, "child")
	child.SetAttributes(
		attribute.String("sentry.op", "db.query"),
		attribute.String("sentry.origin", "auto.db"),
		attribute.StringSlice("tables", []string{"users"}),
		attribute.Float64("not a number", math.NaN()),
		attribute.Builder{Key: "invalid"},
		attribute.Builder{Key: "sentry.op"},
		attribute.Bool("sentry.origin", true),
	)
	child.SetName("renamed")
	child.End()
	child.SetAttributes(attribute.Bool("after end", true))
	child.SetName("after end")
	child.SetStatus(SpanStatusAborted)
	root.SetAttributes(attribute.Int("n", 2), attribute.String("sentry.segment.name.source", "route"))
	root.End()

	tx := transport.Transactions()[0]
	span := tx.Spans[0]
	got := []any{tx.Trace.Data, tx.TransactionInfo.Source, span.Op, span.Origin, span.Data, span.Description, span.Status}
	want := []any{map[string]any{"n": 2.0}, SourceRoute, "db.query", SpanOrigin("auto.db"), map[string]any{"tables": []any{"users"}}, "renamed", SpanStatusOK}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("sent transaction mismatch (-want +got):\n%s", diff)
	}
}

func TestSamplingContext(t *testing.T) {
	type key struct{}
	var got SamplingContext
	client, _ := newCaptureTestClient(t, ClientOptions{TracesSampler: func(samplingContext SamplingContext) float64 {
		got = samplingContext
		return 1
	}})
	ctx := context.WithValue(ContextWithClient(context.Background(), client), key{}, "value")
	StartSpan(ctx, "GET /orders", WithOpName("http.server"), WithSpanAttributes(attribute.String("http.request.method", "GET")))

	if got.Name != "GET /orders" || got.Context.Value(key{}) != "value" {
		t.Errorf("sampler got the name %q and the context value %v", got.Name, got.Context.Value(key{}))
	}
	if SpanFromContext(got.Context) != nil {
		t.Error("the sampler got the span it decides on")
	}
	want := map[string]attribute.Value{
		"http.request.method":        attribute.StringValue("GET"),
		"sentry.op":                  attribute.StringValue("http.server"),
		"sentry.origin":              attribute.StringValue("manual"),
		"sentry.segment.name.source": attribute.StringValue("custom"),
	}
	if diff := cmp.Diff(want, got.Attributes, cmp.AllowUnexported(attribute.Value{})); diff != "" {
		t.Errorf("sampler attributes mismatch (-want +got):\n%s", diff)
	}
}

func TestNilSpan(t *testing.T) {
	var span *Span
	span.SetName("name")
	span.SetStatus(SpanStatusOK)
	span.SetAttributes(attribute.Int("n", 1))
	span.End()
	if span.TraceID() != zeroTraceID || span.SpanID() != zeroSpanID || span.GetTransaction() != nil {
		t.Error("a nil span has an identity")
	}
	if headers := span.ToSentryTrace() + span.ToTraceparent() + span.ToBaggage(); headers != "" {
		t.Errorf("a nil span propagates %q", headers)
	}
	if span.Context() != context.Background() {
		t.Error("a nil span has no background context")
	}
}

// testContextKey is used to store a value in a context so that we can check
// that SDK operations on that context preserve the original context values.
type testContextKey struct{}
type testContextValue struct{}

func NewTestContext(options ClientOptions) context.Context {
	if options.Transport == nil {
		options.Transport = &MockTransport{}
	}
	client, err := NewClient(options)
	if err != nil {
		panic(err)
	}
	ctx := context.WithValue(context.Background(), testContextKey{}, testContextValue{})
	ctx, _ = WithScope(ctx)
	return ContextWithClient(ctx, client)
}

// A SpanCheck is a test helper describing span properties that can be checked
// with the Check method.
type SpanCheck struct {
	Sampled     Sampled
	ZeroTraceID bool
	ZeroSpanID  bool
	RecorderLen int
}

func (c SpanCheck) Check(t *testing.T, span *Span) {
	t.Helper()

	// Invariant: original context values are preserved
	gotCtx := span.Context()
	if _, ok := gotCtx.Value(testContextKey{}).(testContextValue); !ok {
		t.Errorf("original context value lost")
	}
	// Invariant: SpanFromContext(span.Context) == span
	if SpanFromContext(gotCtx) != span {
		t.Errorf("span not in its context")
	}

	if got := span.TraceID() == zeroTraceID; got != c.ZeroTraceID {
		want := "zero"
		if !c.ZeroTraceID {
			want = "non-" + want
		}
		t.Errorf("got TraceID = %s, want %s", span.TraceID(), want)
	}
	if got := span.SpanID() == zeroSpanID; got != c.ZeroSpanID {
		want := "zero"
		if !c.ZeroSpanID {
			want = "non-" + want
		}
		t.Errorf("got SpanID = %s, want %s", span.SpanID(), want)
	}
	if got, want := span.sampled, c.Sampled; got != want {
		t.Errorf("got Sampled = %v, want %v", got, want)
	}

	if got, want := len(span.spanRecorder().spans), c.RecorderLen; got != want {
		t.Errorf("got %d spans in recorder, want %d", got, want)
	}

	if span.startTime.IsZero() {
		t.Error("start time not set")
	}
	if span.endTime.IsZero() {
		t.Error("end time not set")
	}
	if span.endTime.Before(span.startTime) {
		t.Error("end time before start time")
	}
}

func TestContinueFromHeaders(t *testing.T) {
	tests := []struct {
		name       string
		traceStr   string
		baggageStr string
		// Using a pointer to Span so we don't implicitly copy Span.mu mutex
		wantSpan *Span
	}{
		{
			name:       "No sentry-trace or baggage => new trace, unfrozen DSC",
			traceStr:   "",
			baggageStr: "",
			wantSpan: &Span{
				sampled: 0,
				dynamicSamplingContext: DynamicSamplingContext{
					Frozen:  false,
					Entries: nil,
				},
			},
		},
		{
			name:       "baggage => new trace, unfrozen DSC",
			traceStr:   "",
			baggageStr: "other-vendor-key1=value1;value2, other-vendor-key2=value3",
			wantSpan: &Span{
				sampled: 0,
				dynamicSamplingContext: DynamicSamplingContext{
					Frozen:  false,
					Entries: nil,
				},
			},
		},
		{
			name:       "sentry-trace and no baggage => the root builds the DSC later",
			traceStr:   "bc6d53f15eb88f4320054569b8c553d4-b72fa28504b07285-1",
			baggageStr: "",
			wantSpan: &Span{
				traceID:      TraceIDFromHex("bc6d53f15eb88f4320054569b8c553d4"),
				parentSpanID: SpanIDFromHex("b72fa28504b07285"),
				sampled:      1,
			},
		},
		{
			name:       "sentry-trace and malformed baggage => continue without a DSC",
			traceStr:   "bc6d53f15eb88f4320054569b8c553d4-b72fa28504b07285-1",
			baggageStr: "invalid baggage @@@",
			wantSpan: &Span{
				traceID:      TraceIDFromHex("bc6d53f15eb88f4320054569b8c553d4"),
				parentSpanID: SpanIDFromHex("b72fa28504b07285"),
				sampled:      1,
			},
		},
		{
			name:       "sentry-trace and baggage with Sentry values => we freeze immediately.",
			traceStr:   "bc6d53f15eb88f4320054569b8c553d4-b72fa28504b07285-1",
			baggageStr: "sentry-trace_id=bc6d53f15eb88f4320054569b8c553d4,sentry-public_key=public,sentry-sample_rate=1",
			wantSpan: &Span{
				traceID:      TraceIDFromHex("bc6d53f15eb88f4320054569b8c553d4"),
				parentSpanID: SpanIDFromHex("b72fa28504b07285"),
				sampled:      1,
				dynamicSamplingContext: DynamicSamplingContext{
					Frozen: true,
					Entries: map[string]string{
						"public_key":  "public",
						"sample_rand": "0.375700",
						"sample_rate": "1",
						"trace_id":    "bc6d53f15eb88f4320054569b8c553d4",
					},
				},
			},
		},
		{
			name:       "conflicting DSC retains the incoming trace",
			traceStr:   "bc6d53f15eb88f4320054569b8c553d4-b72fa28504b07285-1",
			baggageStr: "sentry-trace_id=11111111111111111111111111111111,sentry-sample_rate=0.25",
			wantSpan: &Span{
				traceID:      TraceIDFromHex("bc6d53f15eb88f4320054569b8c553d4"),
				parentSpanID: SpanIDFromHex("b72fa28504b07285"),
				sampled:      SampledTrue,
			},
		},
		{
			name:       "no sentry-trace and baggage with Sentry values => new trace, unfrozen DSC",
			baggageStr: "sentry-trace_id=d49d9bf66f13450b81f65bc51cf49c03,sentry-public_key=public,sentry-sample_rate=1",
			wantSpan: &Span{
				sampled: 0,
				dynamicSamplingContext: DynamicSamplingContext{
					Frozen:  false,
					Entries: nil,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Span{}
			var scope *Scope
			s.ctx, scope = WithScope(context.Background())
			spanOption := ContinueFromHeaders(tt.traceStr, tt.baggageStr)
			spanOption.applySpan(s)
			require.Equal(t, scope.propagationContextSnapshot().TraceID, s.traceID)
			if tt.wantSpan.traceID == zeroTraceID {
				require.NotEqual(t, zeroTraceID, s.traceID)
				tt.wantSpan.traceID = s.traceID
			}

			if diff := cmp.Diff(tt.wantSpan, s, cmp.Options{
				cmp.AllowUnexported(Span{}),
				cmpopts.IgnoreFields(Span{}, "ctx", "mu"),
			}); diff != "" {
				t.Fatalf("Expected no difference on spans, got: %s", diff)
			}
		})
	}
}

func TestSpanFromContextWithoutSpan(t *testing.T) {
	t.Parallel()

	assert.Nil(t, SpanFromContext(context.Background()))
	assert.Nil(t, SpanFromContext(nil)) //nolint:staticcheck // Verify the nil-context fallback.
}

func TestDoubleSampling(t *testing.T) {
	transport := &MockTransport{}
	ctx := NewTestContext(ClientOptions{
		SampleRate:       new(0.0),
		TracesSampleRate: new(1.0),
		Transport:        transport,
	})
	_, span := StartSpan(ctx, "name", WithOpName("op"))

	// CaptureError should not send any event because of SampleRate.
	CaptureError(ctx, errors.New("ignored"))
	if got := len(transport.Events()); got != 0 {
		t.Fatalf("got %d events, want 0", got)
	}

	// Finish should send one transaction event, always sampled via
	// TracesSampleRate.
	span.End()
	if got := len(transport.Transactions()); got != 1 {
		t.Fatalf("got %d transactions, want 1", got)
	}
}

func TestSample(t *testing.T) {
	var ctx context.Context
	var span *Span

	// tracing is disabled
	ctx = NewTestContext(ClientOptions{})
	_, span = StartSpan(ctx, "name", WithOpName("op"))
	if got := span.sampled; got != SampledUndefined {
		t.Fatalf("got %s, want %s", got, SampledUndefined)
	}

	// explicit sampling decision
	ctx = NewTestContext(ClientOptions{
		TracesSampleRate: new(0.0),
	})
	_, span = StartSpan(ctx, "name", WithOpName("op"), WithSpanSampled(SampledTrue))
	if got := span.explicitSampled; got != SampledTrue {
		t.Fatalf("got %s, want %s", got, SampledTrue)
	}

	// traces sampler
	ctx = NewTestContext(ClientOptions{
		TracesSampler: func(_ SamplingContext) float64 {
			return 1.0
		},
	})
	_, span = StartSpan(ctx, "name", WithOpName("op"))
	if got := span.sampled; got != SampledTrue {
		t.Fatalf("got %s, want %s", got, SampledTrue)
	}

	// parent sampling decision
	ctx = NewTestContext(ClientOptions{
		TracesSampleRate: new(1.0),
	})
	ctx, _ = StartSpan(ctx, "name", WithOpName("op"))
	_, childSpan := StartSpan(ctx, "child")
	if got := childSpan.sampled; got != SampledTrue {
		t.Fatalf("got %s, want %s", got, SampledTrue)
	}

	// traces sample rate
	ctx = NewTestContext(ClientOptions{
		TracesSampleRate: new(1.0),
	})
	_, span = StartSpan(ctx, "name", WithOpName("op"))
	if got := span.sampled; got != SampledTrue {
		t.Fatalf("got %s, want %s", got, SampledTrue)
	}
}

func TestSampleRatePropagation(t *testing.T) {
	tests := []struct {
		name                   string
		clientOptions          ClientOptions
		traceHeader            string
		baggageHeader          string
		expectedRate           float64
		expectedBaggageEntries []string
	}{
		{
			name:                   "Tracing disabled",
			clientOptions:          ClientOptions{},
			traceHeader:            "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-1",
			baggageHeader:          "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=true,sentry-sample_rate=1",
			expectedRate:           0.0,
			expectedBaggageEntries: nil,
		},
		{
			name: "Inherit from parent - sampled flag = 1",
			clientOptions: ClientOptions{
				TracesSampleRate: new(0.0),
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-1",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=true,sentry-sample_rate=1",
			expectedRate:  1.0,
			expectedBaggageEntries: []string{
				"sentry-sampled=true",
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=1",
			},
		},
		{
			name: "Inherit from parent - sampled flag = 0",
			clientOptions: ClientOptions{
				TracesSampleRate: new(0.0),
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-0",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=false,sentry-sample_rate=0.0",
			expectedRate:  0.0,
			expectedBaggageEntries: []string{
				"sentry-sampled=false",
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=0",
			},
		},
		{
			name: "Inherit from parent - defer sampled flag",
			clientOptions: ClientOptions{
				TracesSampleRate: new(0.0),
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
			expectedRate:  0.0,
			expectedBaggageEntries: []string{
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=0",
			},
		},
		{
			name: "TracesSampler with sampled flag = 1",
			clientOptions: ClientOptions{
				TracesSampler: func(_ SamplingContext) float64 {
					return 0.8
				},
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-1",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=true,sentry-sample_rate=1",
			expectedRate:  0.8,
			expectedBaggageEntries: []string{
				"sentry-sampled=true",
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=1",
			},
		},
		{
			name: "TracesSampler with sampled flag = 0",
			clientOptions: ClientOptions{
				TracesSampler: func(_ SamplingContext) float64 {
					return 0.8
				},
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-0",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=false,sentry-sample_rate=0.0",
			expectedRate:  0.8,
			expectedBaggageEntries: []string{
				"sentry-sampled=false",
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=0.0",
			},
		},
		{
			name: "TracesSampler - defer sampled flag",
			clientOptions: ClientOptions{
				TracesSampler: func(_ SamplingContext) float64 {
					return 0.8
				},
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
			expectedRate:  0.8,
			expectedBaggageEntries: []string{
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=0.8",
			},
		},
		{
			name: "TracesSampleRate with sampled flag = 1",
			clientOptions: ClientOptions{
				TracesSampleRate: new(0.4),
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-1",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=true,sentry-sample_rate=1",
			expectedRate:  1.0,
			expectedBaggageEntries: []string{
				"sentry-sampled=true",
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=1",
			},
		},
		{
			name: "TracesSampleRate with sampled flag = 0",
			clientOptions: ClientOptions{
				TracesSampleRate: new(0.4),
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-0",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=false,sentry-sample_rate=0.0",
			expectedRate:  0.0,
			expectedBaggageEntries: []string{
				"sentry-sampled=false",
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=0",
			},
		},
		{
			name: "TracesSampleRate - defer sampled flag",
			clientOptions: ClientOptions{
				TracesSampleRate: new(0.4),
			},
			traceHeader:   "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963",
			baggageHeader: "sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
			expectedRate:  0.4,
			expectedBaggageEntries: []string{
				"sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
				"sentry-sample_rate=0.4",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &MockTransport{}
			ctx := NewTestContext(ClientOptions{
				TracesSampler:    tt.clientOptions.TracesSampler,
				TracesSampleRate: tt.clientOptions.TracesSampleRate,
				Transport:        transport,
			})

			options := []SpanOption{
				ContinueFromHeaders(tt.traceHeader, tt.baggageHeader),
			}
			_, transaction := StartSpan(ctx, "test-transaction", options...)
			transaction.End()

			baggage := transaction.ToBaggage()
			for _, header := range tt.expectedBaggageEntries {
				if !strings.Contains(baggage, header) {
					t.Errorf("Expected baggage header to contain %q, got %q", header, baggage)
				}
			}

			if transaction.sampleRate != tt.expectedRate {
				t.Errorf("Expected sample rate %f, got %f", tt.expectedRate, transaction.sampleRate)
			}
		})
	}
	t.Run("captures retain root sampling metadata", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			option SpanOption
		}{
			{name: "sampled"},
			{name: "unsampled", option: WithSpanSampled(SampledFalse)},
			{name: "incoming baggage", option: ContinueFromHeaders("11111111111111111111111111111111-2222222222222222-1", "sentry-trace_id=11111111111111111111111111111111,sentry-public_key=upstream,sentry-sampled=true")},
			{name: "frozen empty baggage", option: ContinueFromHeaders("11111111111111111111111111111111-2222222222222222-1", "")},
		} {
			t.Run(test.name, func(t *testing.T) {
				client, transport := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(1.0), Release: "scope-release"})
				ctx, _ := WithScope(ContextWithClient(context.Background(), client))
				options := []SpanOption{}
				if test.option != nil {
					options = append(options, test.option)
				}
				rootCtx, root := StartSpan(ctx, "root", options...)
				want := root.dynamicSamplingContextForPropagation()
				require.NotEmpty(t, CaptureMessage(rootCtx, "before"))
				root.End()
				require.NotEmpty(t, CaptureMessage(rootCtx, "after"))
				events := transport.Events()
				require.Len(t, events, 2)
				for _, event := range events {
					require.Equal(t, want.Entries, event.sdkMetaData.dsc.Entries)
					require.Equal(t, root.TraceID().String(), event.Contexts[traceContextKey][traceIDContextKey])
				}
			})
		}
	})

	t.Run("disabled tracing preserves incoming decisions", func(t *testing.T) {
		for _, test := range []struct {
			name, header string
			want         Sampled
		}{
			{name: "true", header: "11111111111111111111111111111111-2222222222222222-1", want: SampledTrue},
			{name: "false", header: "11111111111111111111111111111111-2222222222222222-0", want: SampledFalse},
			{name: "undefined", header: "11111111111111111111111111111111-2222222222222222", want: SampledUndefined},
			{name: "fresh", want: SampledUndefined},
		} {
			t.Run(test.name, func(t *testing.T) {
				client, transport := newCaptureTestClient(t, ClientOptions{})
				ctx, _ := WithScope(ContextWithClient(context.Background(), client))
				_, root := StartSpan(ctx, "disabled", ContinueFromHeaders(test.header, ""))
				require.Equal(t, test.want, root.sampled)
				root.End()
				require.Empty(t, transport.Envelopes())
				require.Nil(t, client.reports.TakeReport())
			})
		}
	})

	t.Run("child inherits the parent decision across client changes", func(t *testing.T) {
		enabled, _ := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(1.0)})
		disabled, _ := newCaptureTestClient(t, ClientOptions{})
		ctx, _ := WithScope(ContextWithClient(context.Background(), enabled))
		rootCtx, _ := StartSpan(ctx, "root")
		_, child := StartSpan(ContextWithClient(rootCtx, disabled), "child", WithSpanSampled(SampledFalse))
		require.Equal(t, SampledTrue, child.sampled)
	})
}

func TestTracesSamplerReceivesRemoteParent(t *testing.T) {
	t.Parallel()

	ptrFloat := func(f float64) *float64 { return &f }

	tests := []struct {
		name                 string
		traceHeader          string
		baggageHeader        string
		wantParentSampled    Sampled
		wantParentSampleRate *float64
	}{
		{
			name:                 "remote parent sampled=true with rate",
			traceHeader:          "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-1",
			baggageHeader:        "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=true,sentry-sample_rate=0.8",
			wantParentSampled:    SampledTrue,
			wantParentSampleRate: ptrFloat(0.8),
		},
		{
			name:                 "remote parent sampled=false with rate",
			traceHeader:          "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963-0",
			baggageHeader:        "sentry-trace_id=423d7a0fb16128c8503f067d8447caba,sentry-sampled=false,sentry-sample_rate=0.1",
			wantParentSampled:    SampledFalse,
			wantParentSampleRate: ptrFloat(0.1),
		},
		{
			name:                 "remote parent sampled=defer no rate",
			traceHeader:          "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963",
			baggageHeader:        "sentry-trace_id=423d7a0fb16128c8503f067d8447caba",
			wantParentSampled:    SampledUndefined,
			wantParentSampleRate: nil,
		},
		{
			name:                 "no remote parent",
			traceHeader:          "",
			baggageHeader:        "",
			wantParentSampled:    SampledUndefined,
			wantParentSampleRate: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gotCtx SamplingContext
			ctx := NewTestContext(ClientOptions{
				TracesSampler: func(samplingContext SamplingContext) float64 {
					gotCtx = samplingContext
					return 1.0
				},
			})

			_, txn := StartSpan(ctx, "test-txn", ContinueFromHeaders(tt.traceHeader, tt.baggageHeader))
			txn.End()

			assert.Equal(t, tt.wantParentSampled, gotCtx.ParentSampled)
			assert.Equal(t, tt.wantParentSampleRate, gotCtx.ParentSampleRate)
		})
	}
}

func TestDoesNotCrashWithEmptyContext(_ *testing.T) {
	// This test makes sure that we can still start and finish transactions
	// with empty context (for example, when Sentry SDK is not initialized)
	ctx := context.Background()
	_, tx := StartSpan(ctx, "op")
	tx.sampled = SampledTrue
	tx.End()
}

func TestUnsetStatusIsSentAsOK(t *testing.T) {
	client, transport := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(1.0)})
	ctx, root := StartSpan(ContextWithClient(context.Background(), client), "root")
	_, child := StartSpan(ctx, "child")
	child.End()
	CaptureMessage(ctx, "inside the root")
	root.End()

	tx := transport.Transactions()[0]
	if tx.Trace.Status != SpanStatusOK || tx.Spans[0].Status != SpanStatusOK {
		t.Errorf("status = %v, child status = %v, want ok for both", tx.Trace.Status, tx.Spans[0].Status)
	}
	if got, ok := transport.Events()[0].Contexts[traceContextKey]["status"]; ok {
		t.Errorf("status in the trace context of an event = %v, want none: the span has not ended", got)
	}
}

func TestGetTransactionWithProperTransactionsSpans(t *testing.T) {
	ctx := NewTestContext(ClientOptions{})
	transactionCtx, transaction := StartSpan(ctx, "transaction")
	child1Ctx, child1 := StartSpan(transactionCtx, "child1")
	_, child2 := StartSpan(transactionCtx, "child2")
	_, grandchild := StartSpan(child1Ctx, "grandchild")

	assertEqual(t, transaction.GetTransaction(), transaction)
	assertEqual(t, child1.GetTransaction(), transaction)
	assertEqual(t, child2.GetTransaction(), transaction)
	assertEqual(t, grandchild.GetTransaction(), transaction)

	// Another transaction, unrelated to the first one
	_, anotherTransaction := StartSpan(ctx, "another transaction")

	assertNotEqual(t, transaction, anotherTransaction)
	assertEqual(t, anotherTransaction.GetTransaction(), anotherTransaction)
}

// This test checks that there are no concurrent reads/writes to
// substructures in scope.contexts.
// See https://github.com/getsentry/sentry-go/issues/570 for more details.
func TestConcurrentContextAccess(_ *testing.T) {
	ctx := NewTestContext(ClientOptions{
		TracesSampleRate: new(1.0),
	})
	scope := ScopeFromContext(ctx)

	const writersNum = 200

	// Unbuffered channel, writing to it will be block if nobody reads
	c := make(chan *Span)

	// Start writers
	for range writersNum {
		go func() {
			_, transaction := StartSpan(ctx, "test")
			c <- transaction
			scope.SetContext("device", Context{"test": "bla"})
		}()
	}

	var wg sync.WaitGroup
	wg.Add(writersNum)

	// Start readers
	go func() {
		for transaction := range c {
			go func() {
				defer wg.Done()
				// While finalizing every transaction, scope.Contexts and Event.Contexts fields
				// will be accessed, e.g. in environmentIntegration.processor()
				transaction.End()
			}()
		}
	}()

	wg.Wait()
}

func TestAdjustingTransactionSourceBeforeSending(t *testing.T) {
	tests := []struct {
		name                   string
		inputTransactionSource TransactionSource
		wantTransactionSource  TransactionSource
	}{
		{
			name:                   "Invalid transaction source",
			inputTransactionSource: "invalidSource",
			wantTransactionSource:  "custom",
		},
		{
			name:                   "Valid transaction source",
			inputTransactionSource: SourceTask,
			wantTransactionSource:  "task",
		},
		{
			name:                   "Empty transaction source",
			inputTransactionSource: "",
			wantTransactionSource:  "custom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &MockTransport{}
			ctx := NewTestContext(ClientOptions{
				TracesSampleRate: new(1.0),
				Transport:        transport,
			})
			_, transaction := StartSpan(
				ctx,
				"Test Transaction",
				WithTransactionSource(tt.inputTransactionSource),
			)
			transaction.End()

			sent := transport.Transactions()[0]

			assertEqual(t, sent.TransactionInfo.Source, tt.wantTransactionSource)
		})
	}
}

// This is a regression test for https://github.com/getsentry/sentry-go/issues/587
// Without the "spans can be finished only once" fix, this test will fail
// when run with race detection ("-race").
func TestSpanFinishConcurrentlySendsOnce(t *testing.T) {
	t.Parallel()
	client, transport := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(1.0)})
	ctx, _ := WithScope(ContextWithClient(context.Background(), client))
	_, transaction := StartSpan(ctx, "op")

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for range 100 {
				transaction.End()
			}
		})
	}
	wg.Wait()

	if got := len(transport.Transactions()); got != 1 {
		t.Fatalf("sent %d transactions, want 1", got)
	}
}

func TestContextPropagationHeaders(t *testing.T) {
	t.Run("no scope", func(t *testing.T) {
		client, _ := newCaptureTestClient(t, ClientOptions{})
		ctx := ContextWithClient(context.Background(), client)
		require.Empty(t, GetTraceparent(ctx))
		require.Empty(t, GetTraceparentW3C(ctx))
		require.Empty(t, GetBaggage(ctx))
	})

	t.Run("scope propagation context", func(t *testing.T) {
		client, _ := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(0.0)})
		traceID := TraceIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		spanID := SpanIDFromHex("bbbbbbbbbbbbbbbb")
		for _, test := range []struct {
			name, suffix, flags, release string
			sampled                      Sampled
			staticZero                   bool
		}{
			{name: "undefined", flags: "00", release: "scope-release"},
			{name: "sampled", suffix: "-1", flags: "01", release: "scope-release", sampled: SampledTrue},
			{name: "unsampled", suffix: "-0", flags: "00", release: "scope-release", sampled: SampledFalse},
			{name: "static zero deferred", suffix: "-0", flags: "00", staticZero: true},
			{name: "static zero sampled", suffix: "-1", flags: "01", sampled: SampledTrue, staticZero: true},
			{name: "static zero unsampled", suffix: "-0", flags: "00", sampled: SampledFalse, staticZero: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				ctx, scope := WithScope(context.Background())
				dsc := DynamicSamplingContext{Frozen: true}
				if test.release != "" {
					dsc.Entries = map[string]string{"release": test.release}
				}
				propagation := PropagationContext{TraceID: traceID, SpanID: spanID, Sampled: test.sampled, DynamicSamplingContext: dsc}
				if test.staticZero {
					ctx = ContextWithClient(ctx, client)
					propagation.ParentSpanID = SpanID{3}
					dsc.Entries = map[string]string{traceIDContextKey: traceID.String(), "public_key": "upstream"}
					propagation.DynamicSamplingContext = dsc
				}
				scope.SetPropagationContext(propagation)
				ids := traceID.String() + "-" + spanID.String()
				require.Equal(t, ids+test.suffix, GetTraceparent(ctx))
				require.Equal(t, "00-"+ids+"-"+test.flags, GetTraceparentW3C(ctx))
				assertBaggageStringsEqual(t, GetBaggage(ctx), dsc.String())
				wantDecision := test.sampled
				if test.staticZero && wantDecision == SampledUndefined {
					wantDecision = SampledFalse
				}
				require.Equal(t, wantDecision, scope.propagationContextSnapshot().Sampled)
			})
		}
	})

	t.Run("static zero sample rate", func(t *testing.T) {
		creator, _ := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(0.0), Release: "creator"})
		replacement, replacementTransport := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(0.0), Release: "replacement"})
		ctx, scope := WithScope(ContextWithClient(context.Background(), creator))

		require.Equal(t, SampledUndefined, scope.propagationContextSnapshot().Sampled)
		require.True(t, strings.HasSuffix(GetTraceparent(ctx), "-0"))
		require.True(t, strings.HasSuffix(GetTraceparentW3C(ctx), "-00"))
		require.False(t, scope.propagationContextSnapshot().DynamicSamplingContext.IsFrozen())

		ctx = ContextWithClient(ctx, replacement)
		baggage := GetBaggage(ctx)
		require.Contains(t, baggage, "sentry-release=replacement")
		require.Contains(t, baggage, "sentry-sampled=false")
		require.Contains(t, baggage, "sentry-sample_rate=0")
		require.NotEmpty(t, CaptureMessage(ctx, "static zero"))
		dsc := requireSingleEvent(t, replacementTransport).sdkMetaData.dsc
		require.Equal(t, SampledFalse, scope.propagationContextSnapshot().Sampled)
		require.Equal(t, "false", dsc.Entries["sampled"])
		require.Equal(t, "0", dsc.Entries["sample_rate"])
	})

	t.Run("deferred external trace and invalid fallback", func(t *testing.T) {
		client, _ := newCaptureTestClient(t, ClientOptions{})
		ctx, scope := WithScope(ContextWithClient(context.Background(), client))
		externalTraceID, externalSpanID := TraceID{1}, SpanID{2}
		client.externalTraceResolver = testExternalResolverFunc(func(ctx context.Context) (TraceID, SpanID, Sampled, bool) {
			if ctx.Value(spanContextKey{}) != nil {
				return TraceID{}, externalSpanID, SampledUndefined, true
			}
			return externalTraceID, externalSpanID, SampledUndefined, true
		})
		require.Equal(t, externalTraceID.String()+"-"+externalSpanID.String(), GetTraceparent(ctx))
		require.Equal(t, "00-"+externalTraceID.String()+"-"+externalSpanID.String()+"-00", GetTraceparentW3C(ctx))
		rootCtx, root := StartSpan(ctx, "native")
		defer root.End()
		require.Equal(t, root.TraceID().String()+"-"+root.SpanID().String(), GetTraceparent(rootCtx))
		require.Equal(t, SampledUndefined, scope.propagationContextSnapshot().Sampled)
	})

	for _, test := range []struct {
		name             string
		release          string
		tracesSampleRate *float64
		wantSampled      Sampled
	}{
		{name: "disabled tracing", release: "disabled-tracing", wantSampled: SampledUndefined},
		{name: "custom client", release: "custom-client", tracesSampleRate: new(1.0), wantSampled: SampledTrue},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := NewClient(ClientOptions{
				Dsn:              testDsn,
				TracesSampleRate: test.tracesSampleRate,
				Release:          test.release,
				Transport:        &MockTransport{},
			})
			require.NoError(t, err)
			ctx, _ := WithScope(context.Background())
			transactionCtx, transaction := StartSpan(ContextWithClient(ctx, client), "transaction")
			require.Equal(t, test.wantSampled, transaction.sampled)
			require.Equal(t, transaction.ToSentryTrace(), GetTraceparent(transactionCtx))
			require.Equal(t, transaction.ToTraceparent(), GetTraceparentW3C(transactionCtx))
			require.Contains(t, GetBaggage(transactionCtx), "sentry-release="+test.release)
		})
	}
}

func TestStrictTraceContinuation(t *testing.T) {
	incomingTraceID := TraceIDFromHex("bc6d53f15eb88f4320054569b8c553d4")
	sentryTrace := "bc6d53f15eb88f4320054569b8c553d4-b72fa28504b07285-1"

	baggageWithOrg := func(orgID string) string {
		return "sentry-org_id=" + orgID + ",sentry-trace_id=bc6d53f15eb88f4320054569b8c553d4"
	}
	baggageWithoutOrg := "sentry-trace_id=bc6d53f15eb88f4320054569b8c553d4"

	tests := []struct {
		name          string
		baggageOrgID  string
		sdkOrgID      uint64
		strict        bool
		wantContinued bool
	}{
		{"strict=false, baggage=1, sdk=1", "1", 1, false, true},
		{"strict=false, baggage=none, sdk=1", "", 1, false, true},
		{"strict=false, baggage=1, sdk=none", "1", 0, false, true},
		{"strict=false, baggage=none, sdk=none", "", 0, false, true},
		{"strict=false, baggage=1, sdk=2", "1", 2, false, false},

		{"strict=true, baggage=1, sdk=1", "1", 1, true, true},
		{"strict=true, baggage=none, sdk=1", "", 1, true, false},
		{"strict=true, baggage=1, sdk=none", "1", 0, true, false},
		{"strict=true, baggage=none, sdk=none", "", 0, true, true},
		{"strict=true, baggage=1, sdk=2", "1", 2, true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &MockTransport{}
			ctx := NewTestContext(ClientOptions{
				Dsn:                     testDsn,
				TracesSampleRate:        new(1.0),
				Transport:               transport,
				StrictTraceContinuation: tt.strict,
				OrgID:                   tt.sdkOrgID,
			})

			baggage := baggageWithoutOrg
			if tt.baggageOrgID != "" {
				baggage = baggageWithOrg(tt.baggageOrgID)
			}

			_, transaction := StartSpan(ctx, "test",
				ContinueFromHeaders(sentryTrace, baggage),
			)
			transaction.End()

			if tt.wantContinued {
				if transaction.TraceID() != incomingTraceID {
					t.Errorf("expected trace to be continued, got new TraceID %s", transaction.TraceID())
				}
			} else {
				if transaction.TraceID() == incomingTraceID {
					t.Errorf("expected new trace, but got continued TraceID %s", transaction.TraceID())
				}
			}
		})
	}
}

func TestGetBaggageForExternalTrace(t *testing.T) {
	t.Parallel()

	externalTraceID := TraceID{1}
	matching := DynamicSamplingContext{Frozen: true, Entries: map[string]string{
		"trace_id": externalTraceID.String(), "public_key": "upstream", "sampled": "true",
	}}
	for _, test := range []struct {
		name string
		dsc  DynamicSamplingContext
		want string
	}{
		{name: "matching trace", dsc: matching, want: matching.String()},
		{name: "different trace", dsc: DynamicSamplingContext{Frozen: true, Entries: map[string]string{
			"trace_id": TraceID{2}.String(), "public_key": "upstream", "sampled": "true",
		}}},
		{name: "missing trace ID", dsc: DynamicSamplingContext{Frozen: true, Entries: map[string]string{"public_key": "upstream"}}, want: "sentry-public_key=upstream"},
		{name: "frozen empty DSC", dsc: DynamicSamplingContext{Frozen: true}},
		{name: "no DSC"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			client, _ := newCaptureTestClient(t, ClientOptions{})
			client.externalTraceResolver = testExternalResolverFunc(func(context.Context) (TraceID, SpanID, Sampled, bool) {
				return externalTraceID, SpanID{3}, SampledUndefined, true
			})
			scope := NewScope()
			scope.SetPropagationContext(PropagationContext{TraceID: externalTraceID, SpanID: SpanID{4}, DynamicSamplingContext: test.dsc})
			ctx := ContextWithClient(ContextWithScope(context.Background(), scope), client)
			before := scope.propagationContextSnapshot()

			assertBaggageStringsEqual(t, GetBaggage(ctx), test.want)
			require.Equal(t, externalTraceID.String()+"-"+(SpanID{3}).String(), GetTraceparent(ctx))
			require.Equal(t, before, scope.propagationContextSnapshot())
		})
	}
}

func TestRootSpanScopeTrace(t *testing.T) {
	continued := PropagationContext{
		TraceID:      TraceIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
		SpanID:       SpanIDFromHex("cccccccccccccccc"),
		ParentSpanID: SpanIDFromHex("bbbbbbbbbbbbbbbb"),
		Sampled:      SampledTrue,
		DynamicSamplingContext: DynamicSamplingContext{Frozen: true, Entries: map[string]string{
			"trace_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sample_rate": "0.25",
		}},
	}
	for _, test := range []struct {
		name        string
		propagation *PropagationContext
	}{
		{name: "new trace"},
		{name: "continued trace", propagation: &continued},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, transport := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(1.0)})
			ctx, scope := WithScope(ContextWithClient(context.Background(), client))
			if test.propagation != nil {
				scope.SetPropagationContext(*test.propagation)
			}
			want := scope.propagationContextSnapshot()

			_, root := StartSpan(ctx, "root")
			require.NotEmpty(t, CaptureMessage(ctx, "spanless"))
			root.End()

			require.Equal(t, SampledTrue, root.sampled)
			if test.propagation == nil {
				require.NotEqual(t, want.TraceID, root.TraceID())
				require.Equal(t, zeroSpanID, root.parentSpanID)
			} else {
				require.Equal(t, want.TraceID, root.TraceID())
				require.Equal(t, want.ParentSpanID, root.parentSpanID)
				require.Equal(t, want.DynamicSamplingContext.Entries, root.dynamicSamplingContextForPropagation().Entries)
			}
			require.Equal(t, want.TraceID.String(), fmt.Sprint(requireSingleEvent(t, transport).Contexts[traceContextKey][traceIDContextKey]))
		})
	}
}

func TestScopeKeepsContinuedSampleRate(t *testing.T) {
	const trace = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb"
	const baggage = "sentry-trace_id=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa,sentry-public_key=upstream"
	for _, test := range []struct {
		name, flag, baggage, want, wantSampled         string
		rootFirst, sampler, secondRoot, rootNotTracing bool
	}{
		{name: "no upstream DSC", want: "0.25", wantSampled: "false"},
		{name: "no upstream DSC, root propagates first", want: "0.25", wantSampled: "false", rootFirst: true},
		{name: "no upstream DSC, sampled upstream", flag: "-1", want: "1", wantSampled: "true"},
		{name: "no upstream DSC, unsampled upstream", flag: "-0", want: "0", wantSampled: "false"},
		{name: "no upstream DSC, sampler overrides upstream", flag: "-0", want: "1", wantSampled: "true", sampler: true},
		{name: "no upstream DSC, second root", want: "0.25", wantSampled: "false", secondRoot: true},
		{name: "no upstream DSC, root of a client without tracing", flag: "-1", want: "1", wantSampled: "true", rootNotTracing: true},
		{name: "deferred upstream", baggage: baggage, want: "0.25"},
		{name: "upstream rate", baggage: baggage + ",sentry-sample_rate=0.5", want: "0.5"},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := ClientOptions{TracesSampleRate: new(0.25)}
			if test.sampler {
				options.TracesSampler = func(SamplingContext) float64 { return 1 }
			}
			client, transport := newCaptureTestClient(t, options)
			ctx, _ := WithScope(ContextWithClient(context.Background(), client))
			rootCtx := ctx
			if test.rootNotTracing {
				rootCtx = ContextWithClient(ctx, NewNoopClient())
			}
			_, root := StartSpan(rootCtx, "root", ContinueFromHeaders(trace+test.flag, test.baggage))
			defer root.End()
			if test.secondRoot {
				_, second := StartSpan(ctx, "second")
				defer second.End()
			}
			if test.rootFirst {
				root.ToBaggage()
			}
			require.NotEmpty(t, CaptureMessage(ctx, "spanless"))

			got := transport.Events()[0].sdkMetaData.dsc.Entries
			require.Equal(t, test.want, got["sample_rate"])
			require.Equal(t, test.wantSampled, got["sampled"])
			if !test.rootNotTracing {
				require.Equal(t, root.dynamicSamplingContextForPropagation().Entries, got)
			}
		})
	}
}

func TestSpanlessTraceparentFollowsRootDecision(t *testing.T) {
	client, _ := newCaptureTestClient(t, ClientOptions{TracesSampler: func(SamplingContext) float64 { return 1 }})
	ctx, _ := WithScope(ContextWithClient(context.Background(), client))
	_, root := StartSpan(ctx, "root", ContinueFromHeaders("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-0", ""))
	defer root.End()

	if traceparent, baggage := GetTraceparent(ctx), GetBaggage(ctx); !strings.HasSuffix(traceparent, "-1") || !strings.Contains(baggage, "sentry-sampled=true") {
		t.Errorf("sentry-trace = %q, baggage = %q, want both sampled", traceparent, baggage)
	}
}

func TestOverlappingRootsKeepTheirSampling(t *testing.T) {
	continued := func(t *testing.T, options ClientOptions) context.Context {
		client, _ := newCaptureTestClient(t, options)
		ctx, scope := WithScope(ContextWithClient(context.Background(), client))
		propagation, err := PropagationContextFromHeaders("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb", "")
		if err != nil {
			t.Fatal(err)
		}
		scope.SetPropagationContext(propagation)
		return ctx
	}
	rate := func(span *Span) string { return span.dynamicSamplingContextForPropagation().Entries["sample_rate"] }

	t.Run("later root propagates first", func(t *testing.T) {
		ctx := continued(t, ClientOptions{TracesSampleRate: new(0.999999)})
		_, first := StartSpan(ctx, "first")
		_, second := StartSpan(ctx, "second")
		if later, earlier := rate(second), rate(first); later != "0.999999" || earlier != "0.999999" {
			t.Errorf("sample rates = %q and %q, want 0.999999 for both", later, earlier)
		}
	})
	t.Run("sampler decides differently", func(t *testing.T) {
		ctx := continued(t, ClientOptions{TracesSampler: func(sc SamplingContext) float64 {
			if sc.Name == "second" {
				return 1
			}
			return 0
		}})
		StartSpan(ctx, "first")
		_, second := StartSpan(ctx, "second")
		if got := second.dynamicSamplingContextForPropagation().Entries; got["sampled"] != "true" || got["sample_rate"] != "1" {
			t.Errorf("DSC of the sampled root = %v, want sampled=true and sample_rate=1", got)
		}
	})
}

func TestSpanlessDSCLeavesDecisionToSampler(t *testing.T) {
	client, transport := newCaptureTestClient(t, ClientOptions{TracesSampler: func(SamplingContext) float64 { return 0 }})
	ctx, scope := WithScope(ContextWithClient(context.Background(), client))
	propagation, err := PropagationContextFromHeaders("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-1", "")
	if err != nil {
		t.Fatal(err)
	}
	scope.SetPropagationContext(propagation)
	CaptureMessage(ctx, "before the root")

	if got := transport.Events()[0].sdkMetaData.dsc.Entries; got["sampled"] != "" || got["sample_rate"] != "" {
		t.Errorf("DSC = %v, want no sampling decision before the sampler ran", got)
	}
}

func TestRootSpansContinuingScopeShareSampling(t *testing.T) {
	client, _ := newCaptureTestClient(t, ClientOptions{TracesSampleRate: new(0.5)})
	ctx, scope := WithScope(ContextWithClient(context.Background(), client))
	propagation, err := PropagationContextFromHeaders("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb", "sentry-trace_id=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa,sentry-public_key=upstream")
	require.NoError(t, err)
	scope.SetPropagationContext(propagation)
	_, first := StartSpan(ctx, "first")
	first.End()
	for range 20 {
		_, root := StartSpan(ctx, "next")
		require.Equal(t, first.TraceID(), root.TraceID())
		require.Equal(t, first.sampled, root.sampled)
		require.Equal(t, "0.5", root.dynamicSamplingContextForPropagation().Entries["sample_rate"])
		root.End()
	}
}

func TestContinueFromRequestHeaders(t *testing.T) {
	traceID, parentID := TraceID{1}, SpanID{2}
	for _, test := range []struct {
		name   string
		parent bool
	}{
		{name: "multiple baggage values"},
		{name: "active parent wins", parent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set(SentryTraceHeader, traceID.String()+"-"+parentID.String()+"-1")
			r.Header.Add(SentryBaggageHeader, "othervendor=value")
			r.Header.Add(SentryBaggageHeader, "sentry-trace_id="+traceID.String())
			r.Header.Add(SentryBaggageHeader, "sentry-public_key=upstream")
			ctx, _ := WithScope(ContextWithClient(context.Background(), NewNoopClient()))
			var parent *Span
			if test.parent {
				ctx, parent = StartSpan(ctx, "parent")
				defer parent.End()
			}
			spanCtx, span := StartSpan(ctx, "request", ContinueFromRequest(r))
			defer span.End()
			if test.parent {
				require.Equal(t, parent.TraceID(), span.TraceID())
				require.Equal(t, parent.SpanID(), span.parentSpanID)
				return
			}
			require.Equal(t, traceID, span.TraceID())
			require.Equal(t, parentID, span.parentSpanID)
			baggage := GetBaggage(spanCtx)
			require.Contains(t, baggage, "sentry-trace_id="+traceID.String())
			require.Contains(t, baggage, "sentry-public_key=upstream")
		})
	}
}

func TestSampleRand(t *testing.T) {
	const trace = "423d7a0fb16128c8503f067d8447caba-d9246d56c61fc963"
	const baggage = "sentry-trace_id=423d7a0fb16128c8503f067d8447caba"
	for _, test := range []struct {
		name, trace, baggage string
		rate                 float64
		want                 string
		sampled              Sampled
	}{
		{"propagated below rate", trace, baggage + ",sentry-sample_rand=0.5", 0.6, "0.5", SampledTrue},
		{"propagated at rate", trace, baggage + ",sentry-sample_rand=0.5", 0.5, "0.5", SampledFalse},
		{"out of range is replaced", trace, baggage + ",sentry-sample_rand=1", 0.75, "0.747450", SampledTrue},
		{"missing without decision", trace, baggage + ",sentry-sample_rate=0.25", 0.5, "0.747450", SampledFalse},
		{"missing with sampled upstream", trace + "-1", baggage + ",sentry-sample_rate=0.25", 0.25, "0.247450", SampledTrue},
		{"missing with unsampled upstream", trace + "-0", baggage + ",sentry-sample_rate=0.8", 0.8, "0.947450", SampledFalse},
		{"upstream rate cannot give its decision", trace + "-1", baggage + ",sentry-sample_rate=0", 0.5, "0.747450", SampledFalse},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := NewTestContext(ClientOptions{TracesSampler: func(SamplingContext) float64 { return test.rate }})
			_, root := StartSpan(ctx, "root", ContinueFromHeaders(test.trace, test.baggage))
			require.Equal(t, test.want, root.dynamicSamplingContextForPropagation().Entries[sampleRandKey])
			require.Equal(t, test.sampled, root.sampled)
		})
	}
}

func TestInvalidSamplerRateIsNotPropagated(t *testing.T) {
	ctx := NewTestContext(ClientOptions{TracesSampler: func(SamplingContext) float64 { return 1.5 }})
	_, root := StartSpan(ctx, "root")
	require.Equal(t, SampledFalse, root.sampled)
	require.NotContains(t, root.dynamicSamplingContextForPropagation().Entries, "sample_rate")
}

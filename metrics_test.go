package sentry

import (
	"context"
	"testing"
	"time"

	"github.com/getsentry/sentry-go/attribute"
	"github.com/getsentry/sentry-go/internal/testutils"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
)

func setupMetricsTest() (context.Context, *MockTransport) {
	ctx := context.Background()
	mockTransport := &MockTransport{}
	mockClient, _ := NewClient(ClientOptions{
		Dsn:           testDsn,
		Transport:     mockTransport,
		Release:       "v1.2.3",
		Environment:   "testing",
		ServerName:    "test-server",
		EnableTracing: true,
	})
	mockClient.sdkIdentifier = "sentry.go"
	mockClient.sdkVersion = "0.10.0"
	ctx, scope := WithScope(ctx)
	ctx = ContextWithClient(ctx, mockClient)
	scope.propagationContext.TraceID = TraceIDFromHex(LogTraceID)
	return ctx, mockTransport
}

func Test_sentryMeter_Methods(t *testing.T) {
	attrs := map[string]attribute.Value{
		"sentry.release":        attribute.StringValue("v1.2.3"),
		"sentry.environment":    attribute.StringValue("testing"),
		"sentry.server.address": attribute.StringValue("test-server"),
		"sentry.sdk.name":       attribute.StringValue("sentry.go"),
		"sentry.sdk.version":    attribute.StringValue("0.10.0"),
	}

	tests := []struct {
		name        string
		metricsFunc func(ctx context.Context, m Meter)
		wantEvents  []MockMetricBatch
	}{
		{
			name: "count",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Count("test.count", 5, WithAttributes(attribute.String("key.string", "value")))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.count",
							Value:   Int64MetricValue(5),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.string": attribute.StringValue("value"),
							}),
							Type: MetricTypeCounter,
							Unit: "",
						},
					},
				},
			},
		},
		{
			name: "distribution",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Distribution("test.distribution", 3.14, WithUnit("ms"), WithAttributes(attribute.Int("key.int", 42)))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.distribution",
							Value:   Float64MetricValue(3.14),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.int": attribute.Int64Value(42),
							}),
							Type: MetricTypeDistribution,
							Unit: "ms",
						},
					},
				},
			},
		},
		{
			name: "gauge",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Gauge("test.gauge", 2.71, WithUnit("requests"), WithAttributes(attribute.Float64("key.float", 1.618)))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.gauge",
							Value:   Float64MetricValue(2.71),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.float": attribute.Float64Value(1.618),
							}),
							Type: MetricTypeGauge,
							Unit: "requests",
						},
					},
				},
			},
		},
		{
			name: "zero count",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Count("test.zero.count", 0, WithAttributes(attribute.String("key.string", "value")))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.zero.count",
							Value:   Int64MetricValue(0),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.string": attribute.StringValue("value"),
							}),
							Type: MetricTypeCounter,
							Unit: "",
						},
					},
				},
			},
		},
		{
			name: "zero distribution",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Distribution("test.zero.distribution", 0, WithUnit("bytes"), WithAttributes(attribute.String("key.string", "value")))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.zero.distribution",
							Value:   Float64MetricValue(0),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.string": attribute.StringValue("value"),
							}),
							Type: MetricTypeDistribution,
							Unit: "bytes",
						},
					},
				},
			},
		},
		{
			name: "zero gauge",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Gauge("test.zero.gauge", 0, WithUnit("connections"), WithAttributes(attribute.String("key.string", "value")))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.zero.gauge",
							Value:   Float64MetricValue(0),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.string": attribute.StringValue("value"),
							}),
							Type: MetricTypeGauge,
							Unit: "connections",
						},
					},
				},
			},
		},
		{
			name: "negative count",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Count("test.negative.count", -10, WithAttributes(attribute.String("key.string", "value")))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.negative.count",
							Value:   Int64MetricValue(-10),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.string": attribute.StringValue("value"),
							}),
							Type: MetricTypeCounter,
							Unit: "",
						},
					},
				},
			},
		},
		{
			name: "negative distribution",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Distribution("test.negative.distribution", -2.5, WithUnit("ms"), WithAttributes(attribute.String("key.string", "value")))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.negative.distribution",
							Value:   Float64MetricValue(-2.5),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.string": attribute.StringValue("value"),
							}),
							Type: MetricTypeDistribution,
							Unit: "ms",
						},
					},
				},
			},
		},
		{
			name: "negative gauge",
			metricsFunc: func(_ context.Context, m Meter) {
				m.Gauge("test.negative.gauge", -5, WithUnit("connections"), WithAttributes(attribute.String("key.string", "value")))
			},
			wantEvents: []MockMetricBatch{
				{
					Metrics: []Metric{
						{
							TraceID: TraceIDFromHex(LogTraceID),
							Name:    "test.negative.gauge",
							Value:   Float64MetricValue(-5),
							Attributes: testutils.MergeMaps(attrs, map[string]attribute.Value{
								"key.string": attribute.StringValue("value"),
							}),
							Type: MetricTypeGauge,
							Unit: "connections",
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, mockTransport := setupMetricsTest()
			meter := NewMeter(ctx)

			tt.metricsFunc(ctx, meter)
			flushFromContext(ctx, testutils.FlushTimeout())

			opts := cmp.Options{
				cmpopts.IgnoreFields(Metric{}, "Timestamp"),
				cmpopts.IgnoreUnexported(MetricValue{}),
				cmp.AllowUnexported(attribute.Value{}),
			}

			gotEvents := mockTransport.MetricBatches()
			if len(gotEvents) != len(tt.wantEvents) {
				t.Fatalf("got %d events, want %d", len(gotEvents), len(tt.wantEvents))
			}

			for i, event := range gotEvents {
				if diff := cmp.Diff(tt.wantEvents[i].Metrics, event.Metrics, opts); diff != "" {
					t.Errorf("event[%d] Metrics mismatch (-want +got):\n%s", i, diff)
				}
				mockTransport.metrics = nil
			}
		})
	}
}

func Test_Meter_ExceedBatchSize(t *testing.T) {
	ctx, mockTransport := setupMetricsTest()
	meter := NewMeter(ctx)
	for range 100 {
		meter.Count("test.count", 1)
	}

	assert.Eventually(t, func() bool {
		events := mockTransport.MetricBatches()
		return len(events) == 1 && len(events[0].Metrics) == 100
	}, testutils.FlushTimeout(), time.Millisecond, "expected one batch with 100 metrics")
}

func Test_sentryMeter_TracePropagationWithTransaction(t *testing.T) {
	ctx, mockTransport := setupMetricsTest()

	// Start a new transaction
	txn := StartTransaction(ctx, "test-transaction")
	defer txn.Finish()

	expectedTraceID := txn.TraceID
	expectedSpanID := txn.SpanID

	meter := NewMeter(ctx)
	meter.WithCtx(txn.Context()).Count("test.count", 42)

	flushFromContext(ctx, testutils.FlushTimeout())

	events := mockTransport.MetricBatches()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	metrics := events[0].Metrics
	if len(metrics) != 1 {
		t.Fatalf("expected 1 metric, got %d", len(metrics))
	}

	metric := metrics[0]

	if metric.TraceID != expectedTraceID {
		t.Errorf("unexpected TraceID: got %s, want %s", metric.TraceID.String(), expectedTraceID.String())
	}
	if metric.SpanID != expectedSpanID {
		t.Errorf("unexpected SpanID: got %s, want %s", metric.SpanID.String(), expectedSpanID.String())
	}
}

func TestSentryMeter_ExplicitScopePrecedesFallbackTrace(t *testing.T) {
	t.Parallel()
	ctx, transport := setupMetricsTest()
	fallback := StartTransaction(ctx, "fallback")
	defer fallback.Finish()
	meter := NewMeter(fallback.Context())
	emitCtx, scope := WithScope(context.Background())
	wantTraceID := TraceIDFromHex("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	wantSpanID := SpanIDFromHex("bbbbbbbbbbbbbbbb")
	scope.SetPropagationContext(PropagationContext{TraceID: wantTraceID, SpanID: wantSpanID})
	meter.WithCtx(emitCtx).Count("explicit.scope", 1)
	flushFromContext(ctx, testutils.FlushTimeout())
	events := transport.MetricBatches()
	if len(events) != 1 || len(events[0].Metrics) != 1 {
		t.Fatalf("captured events = %d, want one metric event", len(events))
	}
	assert.Equal(t, wantTraceID, events[0].Metrics[0].TraceID)
	assert.Equal(t, zeroSpanID, events[0].Metrics[0].SpanID)
}

func Test_sentryMeter_SetAttributes(t *testing.T) {
	ctx, mockTransport := setupMetricsTest()
	meter := NewMeter(ctx)
	meter.SetAttributes(
		attribute.String("key.string", "some str"),
		attribute.Int("key.int", 42),
		attribute.Int64("key.int64", 17),
		attribute.Float64("key.float", 42.2),
		attribute.Bool("key.bool", true),
	)
	meter.Count("test.count", 1)

	flushFromContext(ctx, testutils.FlushTimeout())

	gotEvents := mockTransport.MetricBatches()
	if len(gotEvents) != 1 {
		t.Fatalf("expected 1 event, got %d", len(gotEvents))
	}
	if len(gotEvents[0].Metrics) != 1 {
		t.Fatalf("expected 1 metric, got %d", len(gotEvents[0].Metrics))
	}

	metric := gotEvents[0].Metrics[0]
	attrs := metric.Attributes

	assertEqual(t, attrs["key.string"].AsString(), "some str")
	assertEqual(t, attrs["key.int"].AsInt64(), int64(42))
	assertEqual(t, attrs["key.int64"].AsInt64(), int64(17))
	assertEqual(t, attrs["key.float"].AsFloat64(), 42.2)
	assertEqual(t, attrs["key.bool"].AsBool(), true)
}

func Test_sentryMeter_OptionByPointer(t *testing.T) {
	ctx, mockTransport := setupMetricsTest()
	option := WithAttributes(attribute.String("key", "value"))
	NewMeter(ctx).Count("test.count", 1, &option)

	flushFromContext(ctx, testutils.FlushTimeout())

	assertEqual(t, mockTransport.MetricBatches()[0].Metrics[0].Attributes["key"].AsString(), "value")
}

func Test_sentryMeter_AttributePrecedence(t *testing.T) {
	ctx, mockTransport := setupMetricsTest()
	scope := ScopeFromContext(ctx)
	scope.SetUser(User{ID: "user123", Name: "TestUser"})
	scope.SetAttributes(
		attribute.String("key", "scope-value"),
		attribute.String("sentry.sdk.name", "scope-sdk"),
	)

	meter := NewMeter(ctx)
	meter.SetAttributes(attribute.String("key", "instance-value"))
	meter.SetAttributes(attribute.String("instance-only", "instance"))

	meter.Count("test.precedence", 1,
		WithAttributes(
			attribute.String("key", "call-value"), // Should override instance-level
			attribute.String("call-only", "call"),
		),
	)

	flushFromContext(ctx, testutils.FlushTimeout())

	events := mockTransport.MetricBatches()
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}

	metrics := events[0].Metrics
	if len(metrics) != 1 {
		t.Fatalf("expected 1 metric, got %d", len(metrics))
	}

	attrs := metrics[0].Attributes

	if val, ok := attrs["key"]; !ok {
		t.Error("missing key attribute")
	} else if val.AsString() != "call-value" {
		t.Errorf("expected key=call-value, got %v", val.AsString())
	}

	if val, ok := attrs["instance-only"]; !ok {
		t.Error("missing instance-only attribute")
	} else if val.AsString() != "instance" {
		t.Errorf("expected instance-only=instance, got %v", val.AsString())
	}

	if val, ok := attrs["call-only"]; !ok {
		t.Error("missing call-only attribute")
	} else if val.AsString() != "call" {
		t.Errorf("expected call-only=call, got %v", val.AsString())
	}

	if val, ok := attrs["user.id"]; !ok {
		t.Error("missing user.id attribute from scope")
	} else if val.AsString() != "user123" {
		t.Errorf("expected user.id=user123, got %v", val.AsString())
	}

	if _, ok := attrs["sentry.sdk.name"]; !ok {
		t.Error("missing sentry.sdk.name default attribute")
	}
}

func Test_sentryMeter_EmptyName(t *testing.T) {
	ctx, mockTransport := setupMetricsTest()
	meter := NewMeter(ctx)

	meter.Count("", 1)
	meter.Gauge("", 2.5)
	meter.Distribution("", 3.14)

	flushFromContext(ctx, testutils.FlushTimeout())

	events := mockTransport.MetricBatches()
	if len(events) != 0 {
		t.Fatalf("expected no events with empty name, got %d", len(events))
	}
}

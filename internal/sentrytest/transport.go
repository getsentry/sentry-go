package sentrytest

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/attribute"
	"github.com/getsentry/sentry-go/protocol"
)

// Transport is a [sentry.Transport] that records what a client sends.
type Transport struct {
	mu           sync.Mutex
	envelopes    []*protocol.Envelope
	events       []*sentry.Event
	lastEvent    *sentry.Event
	transactions []*sentry.Transaction
	checkIns     []*CheckIn
	feedback     []*sentry.Event
	logs         []LogBatch
	metrics      []MetricBatch
}

// CheckIn is a check-in captured by [Transport], as sent on the wire.
type CheckIn struct {
	ID            sentry.EventID            `json:"check_in_id"`
	MonitorSlug   string                    `json:"monitor_slug"`
	Status        sentry.CheckInStatus      `json:"status"`
	Duration      float64                   `json:"duration"`
	Release       string                    `json:"release"`
	Environment   string                    `json:"environment"`
	MonitorConfig json.RawMessage           `json:"monitor_config"`
	Contexts      map[string]sentry.Context `json:"contexts"`
}

// LogBatch is a log envelope item captured by [Transport].
type LogBatch struct {
	Logs []sentry.Log
}

// MetricBatch is a metric envelope item captured by [Transport].
type MetricBatch struct {
	Metrics []sentry.Metric
}

// Configure marks delivery as synchronous so captured events are visible immediately.
// Only a synchronous transport can ask the client for that.
func (t *Transport) Configure(options sentry.ClientOptions) {
	sentry.NewHTTPSyncTransport().Configure(options)
}

// SendEnvelope captures an envelope and decodes its events for assertions.
func (t *Transport) SendEnvelope(_ context.Context, envelope *protocol.Envelope) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.envelopes = append(t.envelopes, envelope)
	for _, item := range envelope.Items {
		switch item.Header.Type {
		case protocol.EnvelopeItemTypeTransaction:
			t.transactions = append(t.transactions, decodeMockTransaction(item))
			continue
		case protocol.EnvelopeItemTypeCheckIn:
			t.checkIns = append(t.checkIns, mockDecode[*CheckIn](item.Payload))
			continue
		case protocol.EnvelopeItemTypeFeedback:
			t.feedback = append(t.feedback, mockDecode[*sentry.Event](item.Payload))
			continue
		case protocol.EnvelopeItemTypeLog:
			t.logs = append(t.logs, LogBatch{Logs: decodeMockLogs(item)})
			continue
		case protocol.EnvelopeItemTypeTraceMetric:
			t.metrics = append(t.metrics, MetricBatch{Metrics: decodeMockMetrics(item)})
			continue
		}
		event := decodeMockEvent(item)
		if event == nil {
			continue
		}
		if event.EventID == "" {
			event.EventID = sentry.EventID(envelope.Header.EventID)
		}
		if event.Sdk.Name == "" && envelope.Header.Sdk != nil {
			event.Sdk = *envelope.Header.Sdk
		}
		for _, attachment := range envelope.Items {
			if attachment.Header.Type == protocol.EnvelopeItemTypeAttachment {
				event.Attachments = append(event.Attachments, &sentry.Attachment{
					Filename: attachment.Header.Filename, ContentType: attachment.Header.ContentType, Payload: attachment.Payload,
				})
			}
		}
		t.events = append(t.events, event)
		t.lastEvent = event
	}
	return nil
}
func (t *Transport) Flush(_ context.Context) bool { return true }

// Envelopes returns the captured envelopes.
func (t *Transport) Envelopes() []*protocol.Envelope {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.envelopes)
}

// Events returns captured events decoded from the wire format.
// Values in context and extra maps have JSON types, not their original Go types.
func (t *Transport) Events() []*sentry.Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.events)
}

// Transactions returns captured transactions decoded from the wire format.
// The trace context is decoded into Trace. Values in context and data maps
// have JSON types, not their original Go types.
func (t *Transport) Transactions() []*sentry.Transaction {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.transactions)
}

// LogBatches returns the logs of each captured log envelope item.
func (t *Transport) LogBatches() []LogBatch {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.logs)
}

// MetricBatches returns the metrics of each captured metric envelope item.
func (t *Transport) MetricBatches() []MetricBatch {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.metrics)
}

// CheckIns returns captured check-ins decoded from the wire format.
func (t *Transport) CheckIns() []*CheckIn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.checkIns)
}

// Feedback returns captured user feedback decoded from the wire format.
func (t *Transport) Feedback() []*sentry.Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.feedback)
}

func (t *Transport) Close() {}

// mockDecode panics on invalid payloads so tests cannot silently ignore them.
func mockDecode[T any](raw []byte) T {
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		panic(fmt.Errorf("Transport: %w", err))
	}
	return value
}

func decodeMockEvent(item *protocol.EnvelopeItem) *sentry.Event {
	if item.Header.Type != protocol.EnvelopeItemTypeEvent {
		return nil
	}
	return mockDecode[*sentry.Event](item.Payload)
}

func decodeMockTransaction(item *protocol.EnvelopeItem) *sentry.Transaction {
	payload := mockDecode[struct {
		sentry.Transaction
		Spans []mockSpan `json:"spans"`
	}](item.Payload)
	tx := &payload.Transaction
	for i := range payload.Spans {
		tx.Spans = append(tx.Spans, payload.Spans[i].decode())
	}
	if trace, ok := tx.Contexts["trace"]; ok {
		raw, _ := json.Marshal(trace)
		root := mockDecode[*mockSpan](raw).decode()
		tx.Trace = sentry.TraceContext{
			TraceID: root.TraceID, SpanID: root.SpanID, ParentSpanID: root.ParentSpanID,
			Op: root.Op, Description: root.Description, Status: root.Status, Data: root.Data, Origin: root.Origin,
		}
		delete(tx.Contexts, "trace")
	}
	return tx
}

// mockSpan decodes a span or a trace context, whose IDs and status are strings on the wire.
type mockSpan struct {
	sentry.TransactionSpan
	TraceID      string `json:"trace_id"`
	SpanID       string `json:"span_id"`
	ParentSpanID string `json:"parent_span_id"`
	Status       string `json:"status"`
}

func (s *mockSpan) decode() *sentry.TransactionSpan {
	decodeMockID(s.TraceID, s.TransactionSpan.TraceID[:])
	decodeMockID(s.SpanID, s.TransactionSpan.SpanID[:])
	decodeMockID(s.ParentSpanID, s.TransactionSpan.ParentSpanID[:])
	for status := sentry.SpanStatusOK; status.String() != ""; status++ {
		if status.String() == s.Status {
			s.TransactionSpan.Status = status
			break
		}
	}
	return &s.TransactionSpan
}

func decodeMockLogs(item *protocol.EnvelopeItem) []sentry.Log {
	items := mockDecode[struct{ Items []json.RawMessage }](item.Payload).Items
	logs := make([]sentry.Log, 0, len(items))
	for _, raw := range items {
		log := mockDecode[struct {
			sentry.Log
			TraceID    string                     `json:"trace_id"`
			SpanID     string                     `json:"span_id"`
			Attributes map[string]json.RawMessage `json:"attributes"`
		}](raw)
		decodeMockID(log.TraceID, log.Log.TraceID[:])
		decodeMockID(log.SpanID, log.Log.SpanID[:])
		log.Log.Attributes = decodeMockAttributes(log.Attributes)
		logs = append(logs, log.Log)
	}
	return logs
}

func decodeMockMetrics(item *protocol.EnvelopeItem) []sentry.Metric {
	items := mockDecode[struct{ Items []json.RawMessage }](item.Payload).Items
	metrics := make([]sentry.Metric, 0, len(items))
	for _, raw := range items {
		metric := mockDecode[struct {
			sentry.Metric
			TraceID    string                     `json:"trace_id"`
			SpanID     string                     `json:"span_id"`
			Value      json.RawMessage            `json:"value"`
			Attributes map[string]json.RawMessage `json:"attributes"`
		}](raw)
		decodeMockID(metric.TraceID, metric.Metric.TraceID[:])
		decodeMockID(metric.SpanID, metric.Metric.SpanID[:])
		metric.Metric.Attributes = decodeMockAttributes(metric.Attributes)
		if metric.Type == sentry.MetricTypeCounter {
			metric.Metric.Value = sentry.Int64MetricValue(mockDecode[int64](metric.Value))
		} else {
			metric.Metric.Value = sentry.Float64MetricValue(mockDecode[float64](metric.Value))
		}
		metrics = append(metrics, metric.Metric)
	}
	return metrics
}

func decodeMockID(value string, dst []byte) {
	if value == "" {
		return
	}
	if len(value) != hex.EncodedLen(len(dst)) {
		panic(fmt.Errorf("Transport: invalid ID length %d", len(value)))
	}
	if _, err := hex.Decode(dst, []byte(value)); err != nil {
		panic(fmt.Errorf("Transport: %w", err))
	}
}

func decodeMockAttributes(values map[string]json.RawMessage) map[string]attribute.Value {
	if values == nil {
		return nil
	}
	result := make(map[string]attribute.Value, len(values))
	for key, raw := range values {
		value := mockDecode[struct {
			Type  string
			Value json.RawMessage
		}](raw)
		switch value.Type {
		case "boolean":
			result[key] = attribute.BoolValue(mockDecode[bool](value.Value))
		case "integer":
			var signed int64
			if json.Unmarshal(value.Value, &signed) == nil {
				result[key] = attribute.Int64Value(signed)
			} else {
				result[key] = attribute.Uint64Value(mockDecode[uint64](value.Value))
			}
		case "double":
			result[key] = attribute.Float64Value(mockDecode[float64](value.Value))
		case "string":
			result[key] = attribute.StringValue(mockDecode[string](value.Value))
		case "array":
			var strings []string
			var bools []bool
			var ints []int64
			switch {
			case json.Unmarshal(value.Value, &strings) == nil:
				result[key] = attribute.StringSliceValue(strings)
			case json.Unmarshal(value.Value, &bools) == nil:
				result[key] = attribute.BoolSliceValue(bools)
			case json.Unmarshal(value.Value, &ints) == nil:
				result[key] = attribute.Int64SliceValue(ints)
			default:
				result[key] = attribute.Float64SliceValue(mockDecode[[]float64](value.Value))
			}
		default:
			panic(fmt.Errorf("Transport: unknown attribute type %q", value.Type))
		}
	}
	return result
}

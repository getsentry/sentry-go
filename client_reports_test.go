package sentry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go/attribute"
	"github.com/getsentry/sentry-go/internal/ratelimit"
	"github.com/getsentry/sentry-go/internal/telemetry"
	"github.com/getsentry/sentry-go/internal/testutils"
	"github.com/getsentry/sentry-go/protocol"
	"github.com/getsentry/sentry-go/report"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
)

func TestClientReports_CustomTransport(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		err      error
		reason   report.DiscardReason
		disabled bool
	}{
		{"queue rejection", ErrTransportQueueFull, report.ReasonQueueOverflow, false},
		{"send rejection", errors.New("rejected"), report.ReasonSendError, false},
		{"disabled", ErrTransportQueueFull, report.ReasonQueueOverflow, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewClient(ClientOptions{
				DisableClientReports: tt.disabled,
				Transport: &wrappedTransport{Transport: &noopTransport{}, send: func(context.Context, *protocol.Envelope) error {
					return tt.err
				}},
				BeforeSend: func(event *Event, _ *EventHint) *Event {
					if event.Message == "drop" {
						return nil
					}
					return event
				},
			})
			require.NoError(t, err)
			defer client.Close()
			ctx, _ := WithScope(context.Background())
			client.CaptureMessage(ctx, "drop")
			require.NotEmpty(t, client.CaptureMessage(ctx, "send"))
			testutils.FlushWithTimeout(client, testutils.FlushTimeout())
			pending := client.reports.TakeReport()
			if tt.disabled {
				require.Nil(t, pending)
				return
			}
			require.NotNil(t, pending)
			require.ElementsMatch(t, []report.DiscardedEvent{
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryError, Quantity: 1},
				{Reason: tt.reason, Category: ratelimit.CategoryError, Quantity: 1},
			}, pending.DiscardedEvents)
		})
	}
}

func TestClientReports_TrimmedSpans(t *testing.T) {
	t.Parallel()
	transport := &MockTransport{}
	client, err := NewClient(ClientOptions{
		Transport: transport,
		BeforeSendTransaction: func(tx *Transaction, _ *EventHint) *Transaction {
			tx.Spans = tx.Spans[:1]
			return tx
		},
	})
	require.NoError(t, err)
	defer client.Close()
	client.captureTransaction(context.Background(), &Transaction{Spans: []*TransactionSpan{{}, {}, {}}}, nil)
	require.True(t, testutils.FlushWithTimeout(client, testutils.FlushTimeout()))

	var got report.ClientReport
	for _, envelope := range transport.Envelopes() {
		for _, item := range envelope.Items {
			if item.Header.Type == protocol.EnvelopeItemTypeClientReport {
				require.NoError(t, json.Unmarshal(item.Payload, &got))
			}
		}
	}
	require.Equal(t, []report.DiscardedEvent{
		{Reason: report.ReasonBeforeSend, Category: ratelimit.CategorySpan, Quantity: 2},
	}, got.DiscardedEvents)
}

// TestClientReports_Integration tests that client reports are properly generated
// and sent when events are dropped for various reasons.
func TestClientReports_Integration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		reportOnly bool
		disabled   bool
		status     int
		transport  Transport
	}{
		{"attached", false, false, http.StatusOK, nil},
		{"report-only flush", true, false, http.StatusOK, nil},
		{"disabled", true, true, http.StatusOK, nil},
		{"failed report is retained without retrying", true, false, http.StatusInternalServerError, nil},
		{"wrapped attached", false, false, http.StatusOK, &wrappedTransport{Transport: NewHTTPSyncTransport()}},
		{"wrapped disabled", true, true, http.StatusOK, &wrappedTransport{Transport: NewHTTPSyncTransport()}},
		{"wrapped failed report", true, false, http.StatusInternalServerError, &wrappedTransport{Transport: NewHTTPSyncTransport()}},
		{"wrapped failed event", false, false, http.StatusInternalServerError, &wrappedTransport{Transport: NewHTTPSyncTransport()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var receivedBodies [][]byte
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				receivedBodies = append(receivedBodies, body)
				mu.Unlock()
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"id":"test-event-id"}`))
			}))
			defer srv.Close()

			dsn := strings.Replace(srv.URL, "//", "//test@", 1) + "/1"
			var logSize, metricSize uint64
			c, err := NewClient(ClientOptions{
				Dsn:                  dsn,
				Transport:            tt.transport,
				DisableClientReports: tt.disabled,
				SampleRate:           new(1.0),
				BeforeSend: func(event *Event, _ *EventHint) *Event {
					if event.Message == "drop-me" {
						event.Attachments = nil
						return nil
					}
					return event
				},
				BeforeSendTransaction: func(tx *Transaction, _ *EventHint) *Transaction {
					tx.Spans = nil
					return nil
				},
				BeforeSendFeedback: func(*Event, *EventHint) *Event { return nil },
				BeforeSendLog: func(log *Log) *Log {
					logSize = byteSize(len(log.Body), log.Attributes)
					log.Attributes = nil
					return nil
				},
				BeforeSendMetric: func(metric *Metric) *Metric {
					metricSize = byteSize(len(metric.Name)+8, metric.Attributes)
					metric.Attributes = nil
					return nil
				},
			})
			require.NoError(t, err)
			defer c.Close()

			// A second client's disabled reports must not affect the first client.
			disabled, err := NewClient(ClientOptions{Dsn: testDsn, DisableClientReports: true})
			require.NoError(t, err)
			defer disabled.Close()

			ctx, _ := WithScope(context.Background())
			ctx = ContextWithClient(ctx, c)
			c.CaptureEvent(ctx, &Event{Message: "drop-me", Attachments: []*Attachment{{Payload: []byte("abc")}}})
			c.captureTransaction(ctx, &Transaction{Spans: []*TransactionSpan{{}, {}}}, nil)
			NewLogger(ctx).Info().String("key", "value").Emit("drop-me")
			NewMeter(ctx).Count("drop-me", 1)
			processorCtx, processorScope := WithScope(ctx)
			processorScope.AddEventProcessor(func(event *Event, _ *EventHint) *Event {
				if event.Message == "processor-drop" || event.Contexts["feedback"]["message"] == "processor-drop" {
					event.Attachments = nil
					return nil
				}
				return event
			})
			c.CaptureEvent(processorCtx, &Event{Message: "processor-drop", Attachments: []*Attachment{{Payload: []byte("abc")}}})
			c.CaptureFeedback(ctx, &Feedback{Message: "drop-me"})
			c.CaptureFeedback(processorCtx, &Feedback{Message: "processor-drop"})
			if !tt.reportOnly {
				c.CaptureMessage(ctx, "hi")
			}
			require.True(t, testutils.FlushWithTimeout(c, testutils.FlushTimeout()))

			if tt.disabled {
				mu.Lock()
				count := len(receivedBodies)
				mu.Unlock()
				require.Zero(t, count)
				require.Nil(t, c.reports.TakeReport())
				return
			}
			var got report.ClientReport
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				for _, body := range receivedBodies {
					for line := range bytes.SplitSeq(body, []byte("\n")) {
						var candidate report.ClientReport
						if json.Unmarshal(line, &candidate) == nil && len(candidate.DiscardedEvents) > 0 {
							got = candidate
							return true
						}
					}
				}
				return false
			}, time.Second, 10*time.Millisecond, "no client report received")
			if tt.reportOnly {
				mu.Lock()
				count := len(receivedBodies)
				mu.Unlock()
				require.Equal(t, 1, count, "flush must not retry failed reports")
			}
			pending := c.reports.TakeReport()
			require.False(t, got.Timestamp.IsZero(), "client report missing timestamp")
			want := []report.DiscardedEvent{
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryError, Quantity: 1},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryAttachment, Quantity: 3},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryTransaction, Quantity: 1},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategorySpan, Quantity: 3},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryLog, Quantity: 1},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryLogByte, Quantity: logSize},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryTraceMetric, Quantity: 1},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryTraceMetricByte, Quantity: metricSize},
				{Reason: report.ReasonEventProcessor, Category: ratelimit.CategoryError, Quantity: 1},
				{Reason: report.ReasonEventProcessor, Category: ratelimit.CategoryAttachment, Quantity: 3},
				{Reason: report.ReasonBeforeSend, Category: ratelimit.CategoryFeedback, Quantity: 1},
				{Reason: report.ReasonEventProcessor, Category: ratelimit.CategoryFeedback, Quantity: 1},
			}
			require.ElementsMatch(t, want, got.DiscardedEvents)
			if tt.status == http.StatusOK {
				require.Nil(t, pending)
			} else {
				require.NotNil(t, pending)
				if !tt.reportOnly {
					want = append(want, report.DiscardedEvent{Reason: report.ReasonSendError, Category: ratelimit.CategoryError, Quantity: 1})
				}
				require.ElementsMatch(t, want, pending.DiscardedEvents)
			}
		})
	}
}

// Discard counts follow Relay's size rules.
func TestClientReports_DiscardCounts(t *testing.T) {
	t.Parallel()
	attrs := map[string]attribute.Value{
		"bool":    attribute.BoolValue(false),                      // 4 + 1
		"int":     attribute.Int64Value(math.MinInt64),             // 3 + 8
		"uint":    attribute.Uint64Value(math.MaxUint64),           // 4 + 8
		"float":   attribute.Float64Value(1e-9),                    // 5 + 8
		"string":  attribute.StringValue("\"<é>\"\n"),              // 6 + 7, escaped when serialized
		"bools":   attribute.BoolSliceValue([]bool{true, false}),   // 5 + 2
		"ints":    attribute.Int64SliceValue([]int64{1, 22}),       // 4 + 16
		"floats":  attribute.Float64SliceValue([]float64{1.5}),     // 6 + 8
		"strings": attribute.StringSliceValue([]string{"a", "bc"}), // 7 + 3
	}
	const attrsSize = 5 + 11 + 12 + 13 + 13 + 7 + 20 + 14 + 10

	tests := []struct {
		name string
		item telemetry.Item
		want telemetry.DiscardCounts
	}{
		{"empty log", logItem{&Log{}},
			telemetry.DiscardCounts{ratelimit.CountLog: 1, ratelimit.CountLogByte: 1}},
		{"log", logItem{&Log{Body: "user logged in", Level: LogLevelInfo, Timestamp: time.Now(), Attributes: attrs}},
			telemetry.DiscardCounts{ratelimit.CountLog: 1, ratelimit.CountLogByte: 14 + attrsSize}},
		{"metric", metricItem{&Metric{Name: "http.requests", Type: MetricTypeCounter, Value: Int64MetricValue(7), Attributes: attrs}},
			telemetry.DiscardCounts{ratelimit.CountTraceMetric: 1, ratelimit.CountTraceMetricByte: 13 + 8 + attrsSize}},
		{"check-in", &checkInItem{},
			telemetry.DiscardCounts{ratelimit.CountMonitor: 1}},
		{"transaction", &transactionItem{Transaction: Transaction{Spans: []*TransactionSpan{{}, {}}}},
			telemetry.DiscardCounts{ratelimit.CountTransaction: 1, ratelimit.CountSpan: 3}},
		{"error with attachments", eventItem{Event: &Event{
			Attachments: []*Attachment{{Payload: []byte("abc")}, {Payload: []byte("de")}},
			sdkMetaData: sdkMetaData{scopeAttachments: []*Attachment{{Payload: []byte("scope")}}},
		}}, telemetry.DiscardCounts{ratelimit.CountError: 1, ratelimit.CountAttachment: 10}},
		{"feedback with attachments", feedbackItem{&Event{
			Attachments: []*Attachment{{Payload: []byte("abc")}},
			sdkMetaData: sdkMetaData{feedback: true},
		}}, telemetry.DiscardCounts{ratelimit.CountFeedback: 1, ratelimit.CountAttachment: 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if diff := cmp.Diff(tt.want, tt.item.DiscardCounts()); diff != "" {
				t.Errorf("DiscardCounts() (-want +got):\n%s", diff)
			}
		})
	}
}

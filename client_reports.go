package sentry

import (
	"github.com/getsentry/sentry-go/attribute"
	"github.com/getsentry/sentry-go/internal/ratelimit"
	"github.com/getsentry/sentry-go/internal/telemetry"
)

// DiscardCounts returns client report counts for a dropped event.
func (e eventItem) DiscardCounts() telemetry.DiscardCounts { return e.discardCounts() }

func (e *Event) discardCounts() telemetry.DiscardCounts {
	var counts telemetry.DiscardCounts
	if e.sdkMetaData.feedback {
		counts[ratelimit.CountFeedback] = 1
	} else {
		counts[ratelimit.CountError] = 1
	}
	for _, attachments := range [][]*Attachment{e.sdkMetaData.scopeAttachments, e.Attachments} {
		for _, attachment := range attachments {
			counts[ratelimit.CountAttachment] += uint64(len(attachment.Payload))
		}
	}
	return counts
}

// DiscardCounts returns client report counts for a dropped transaction.
func (t *transactionItem) DiscardCounts() telemetry.DiscardCounts { return t.discardCounts() }

func (t *Transaction) discardCounts() telemetry.DiscardCounts {
	return transactionDiscardCounts(uint64(len(t.Spans)))
}

// transactionDiscardCounts returns client report counts for a dropped transaction with the given child spans.
func transactionDiscardCounts(spans uint64) telemetry.DiscardCounts {
	return telemetry.DiscardCounts{ratelimit.CountTransaction: 1, ratelimit.CountSpan: spans + 1}
}

// DiscardCounts returns client report counts for a dropped check-in.
func (c *checkInItem) DiscardCounts() telemetry.DiscardCounts {
	return telemetry.DiscardCounts{ratelimit.CountMonitor: 1}
}

// DiscardCounts returns client report counts for dropped feedback.
func (f feedbackItem) DiscardCounts() telemetry.DiscardCounts { return f.discardCounts() }

// DiscardCounts returns client report counts for a dropped log.
func (l logItem) DiscardCounts() telemetry.DiscardCounts { return l.discardCounts() }

func (l *Log) discardCounts() telemetry.DiscardCounts {
	return telemetry.DiscardCounts{ratelimit.CountLog: 1, ratelimit.CountLogByte: byteSize(len(l.Body), l.Attributes)}
}

// DiscardCounts returns client report counts for a dropped metric.
func (m metricItem) DiscardCounts() telemetry.DiscardCounts { return m.discardCounts() }

func (m *Metric) discardCounts() telemetry.DiscardCounts {
	return telemetry.DiscardCounts{
		ratelimit.CountTraceMetric:     1,
		ratelimit.CountTraceMetricByte: byteSize(len(m.Name)+valueSize(m.Value.value), m.Attributes),
	}
}

// byteSize returns the byte count of a log or metric, following Relay:
// https://github.com/getsentry/relay/blob/78ba7825b26af2210029e831897e4c4545292294/relay-event-normalization/src/eap/size.rs#L15-L46
func byteSize(size int, attributes map[string]attribute.Value) uint64 {
	for key, value := range attributes {
		size += len(key) + valueSize(value)
	}
	return uint64(max(size, 1))
}

// valueSize returns the byte count of an attribute value, following Relay.
func valueSize(v attribute.Value) int {
	switch v.Type() {
	case attribute.BOOL:
		return 1
	case attribute.INT64, attribute.UINT64, attribute.FLOAT64:
		return 8
	case attribute.STRING:
		return len(v.AsString())
	case attribute.BOOLSLICE:
		return len(v.AsBoolSlice())
	case attribute.INT64SLICE:
		return 8 * len(v.AsInt64Slice())
	case attribute.FLOAT64SLICE:
		return 8 * len(v.AsFloat64Slice())
	case attribute.STRINGSLICE:
		var size int
		for _, s := range v.AsStringSlice() {
			size += len(s)
		}
		return size
	default:
		return 0
	}
}

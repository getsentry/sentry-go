package sentry

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

// This race is between json.Marshal on the scheduler goroutine and user
// mutations on the calling goroutine. It validates that we don't hold
// mutable user data on the SDK.
func TestTelemetryProcessorRace(_ *testing.T) {
	// MockTransport would encode on the calling goroutine.
	client, _ := NewClient(ClientOptions{Dsn: testDsn, Transport: &NoopTransport{}})

	const numEvents = 100
	const numMutations = 500

	var wg sync.WaitGroup

	for i := range numEvents {
		event := NewEvent()
		event.EventID = EventID(fmt.Sprintf("%032x", i))
		event.Level = LevelError
		event.Message = fmt.Sprintf("test event %d", i)
		event.Contexts = map[string]Context{
			"initial_context": {"key": "value"},
			"race_context":    {"initial_key": "initial_value"},
		}
		event.Breadcrumbs = []*Breadcrumb{
			{Message: "initial breadcrumb", Timestamp: time.Now(), Data: map[string]any{}},
		}
		event.Tags = map[string]string{}
		event.User.Data = map[string]string{}
		event.Fingerprint = []string{"initial"}
		event.Request = &Request{Headers: map[string]string{}}
		event.Exception = []Exception{{
			Mechanism:  &Mechanism{Data: map[string]any{}},
			Stacktrace: &Stacktrace{Frames: []Frame{{Vars: map[string]any{}}}},
		}}

		client.CaptureEvent(context.Background(), event)
		// Yield to let the scheduler goroutine start processing
		runtime.Gosched()

		wg.Add(1)
		go func(ev *Event, idx int) {
			defer wg.Done()
			for j := range numMutations {
				// Map writes — "concurrent map read and map write"
				ev.Contexts[fmt.Sprintf("ctx-%d-%d", idx, j)] = Context{
					"dynamic": fmt.Sprintf("value-%d", j),
				}

				ev.Breadcrumbs[0].Message = fmt.Sprintf("breadcrumb-%d-%d", idx, j)

				key := fmt.Sprintf("key-%d", j)
				ev.Contexts["race_context"][key] = j
				ev.Breadcrumbs[0].Data[key] = j
				ev.Tags[key] = key
				ev.User.Data[key] = key
				ev.Fingerprint[0] = key
				ev.Request.Headers[key] = key
				ev.Exception[0].Mechanism.Data[key] = j
				ev.Exception[0].Stacktrace.Frames[0].Vars[key] = j
			}
		}(event, i)
	}

	// Close before waiting, so that encoding is not ordered after the mutations.
	client.Close()
	wg.Wait()
}

func TestTelemetryProcessorRaceSpans(_ *testing.T) {
	// MockTransport would encode on the calling goroutine.
	client, _ := NewClient(ClientOptions{Dsn: testDsn, Transport: &NoopTransport{}})

	const numTransactions = 100
	const numChildren = 4
	const numMutations = 500

	var wg sync.WaitGroup

	for i := range numTransactions {
		children := make([]*Span, 0, numChildren)
		for c := range numChildren {
			child := &Span{
				TraceID:   TraceID{},
				SpanID:    SpanID{},
				Op:        fmt.Sprintf("child.op.%d", c),
				StartTime: time.Now(),
				EndTime:   time.Now(),
				Tags:      map[string]string{"initial": "value"},
				Data:      map[string]any{"initial": "value"},
			}
			children = append(children, child)
		}

		event := NewEvent()
		event.EventID = EventID(fmt.Sprintf("%032x", i))
		event.Type = transactionType
		event.Transaction = fmt.Sprintf("tx %d", i)
		event.StartTime = time.Now()
		event.Timestamp = time.Now()
		event.Spans = children

		client.CaptureEvent(context.Background(), event)
		runtime.Gosched()

		wg.Add(1)
		go func(spans []*Span, idx int) {
			defer wg.Done()
			for j := range numMutations {
				for _, sp := range spans {
					sp.SetTag(fmt.Sprintf("tag-%d-%d", idx, j), fmt.Sprintf("v-%d", j))
					sp.SetData(fmt.Sprintf("data-%d-%d", idx, j), j)
				}
			}
		}(children, i)
	}

	// Close before waiting, so that encoding is not ordered after the mutations.
	client.Close()
	wg.Wait()
}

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
	client, _ := NewClient(ClientOptions{Dsn: testDsn, Transport: &noopTransport{}})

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

// The scheduler goroutine encodes a transaction while the application still
// writes to the spans it started, and a hook can keep the transaction it was given.
func TestTelemetryProcessorRaceSpans(t *testing.T) {
	for _, hook := range []bool{false, true} {
		t.Run(fmt.Sprintf("hook=%v", hook), func(_ *testing.T) {
			// MockTransport would encode on the calling goroutine.
			options := ClientOptions{Dsn: testDsn, EnableTracing: true, TracesSampleRate: 1, Transport: &noopTransport{}}
			var kept *Transaction
			if hook {
				options.BeforeSendTransaction = func(tx *Transaction, _ *EventHint) *Transaction {
					tx.Request = &Request{Headers: map[string]string{"initial": "value"}}
					tx.User.Data = map[string]string{}
					tx.Contexts["nested"] = Context{}
					kept = tx
					return tx
				}
			}
			client, _ := NewClient(options)
			ctx := ContextWithClient(context.Background(), client)

			const numTransactions = 100
			const numChildren = 4
			const numMutations = 500

			var wg sync.WaitGroup

			for i := range numTransactions {
				rootCtx, root := StartSpan(ctx, fmt.Sprintf("tx %d", i))
				root.SetTag("initial", "value")
				root.SetData("initial", "value")
				nested := []string{"initial"}
				children := make([]*Span, 0, numChildren)
				for c := range numChildren {
					_, child := StartSpan(rootCtx, fmt.Sprintf("child %d", c))
					child.SetTag("initial", "value")
					child.SetData("nested", nested)
					child.Finish()
					children = append(children, child)
				}
				root.Finish()
				tx := kept
				runtime.Gosched()

				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					for j := range numMutations {
						key := fmt.Sprintf("key-%d", j)
						nested[0] = key
						for _, sp := range children {
							sp.SetTag(fmt.Sprintf("tag-%d-%d", idx, j), fmt.Sprintf("v-%d", j))
							sp.SetData(fmt.Sprintf("data-%d-%d", idx, j), j)
						}
						if !hook {
							continue
						}
						for _, sp := range tx.Spans {
							sp.Tags[key] = "value"
							sp.Data[key] = j
						}
						tx.Tags[key] = "value"
						tx.Contexts[key] = Context{}
						tx.Contexts["nested"][key] = j
						tx.User.Data[key] = "value"
						tx.Request.Headers[key] = "value"
						tx.Trace.Data[key] = j
					}
				}(i)
			}

			// Close before waiting, so that encoding is not ordered after the mutations.
			client.Close()
			wg.Wait()
		})
	}
}

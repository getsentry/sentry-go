package sentry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/sentrytest"
	"github.com/getsentry/sentry-go/internal/testutils"
	"github.com/getsentry/sentry-go/protocol"
)

// sentFeedback flushes f and returns the feedback context of each feedback it sent.
func sentFeedback(f *sentrytest.Fixture) []sentry.Context {
	f.T.Helper()
	f.Flush()
	var contexts []sentry.Context
	for _, event := range f.Transport.Feedback() {
		contexts = append(contexts, event.Contexts["feedback"])
	}
	return contexts
}

func TestCaptureFeedback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		feedback *sentry.Feedback
		want     []sentry.Context
	}{
		{
			name: "all fields",
			feedback: &sentry.Feedback{
				Message:           "The export button does nothing.",
				ContactEmail:      "jane@example.com",
				Name:              "Jane",
				URL:               "https://example.com/reports",
				AssociatedEventID: "32fd1995636d446385016e2747623e11",
			},
			want: []sentry.Context{{
				"message":             "The export button does nothing.",
				"contact_email":       "jane@example.com",
				"name":                "Jane",
				"url":                 "https://example.com/reports",
				"associated_event_id": "32fd1995636d446385016e2747623e11",
			}},
		},
		{
			name:     "message only",
			feedback: &sentry.Feedback{Message: "Love the new dashboard."},
			want:     []sentry.Context{{"message": "Love the new dashboard."}},
		},
		{
			name: "nil feedback",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
				id := sentry.CaptureFeedback(f.Context, tt.feedback)
				if diff := cmp.Diff(tt.want, sentFeedback(f)); diff != "" {
					t.Fatalf("feedback contexts (-want +got):\n%s", diff)
				}
				if tt.want == nil {
					if id != "" {
						t.Errorf("CaptureFeedback returned %q, want no ID", id)
					}
					return
				}
				sent := f.Transport.Feedback()[0]
				got := []any{sent.EventID, sent.Level, len(f.Events())}
				want := []any{id, sentry.LevelInfo, 0}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("event ID, level, error events (-want +got):\n%s", diff)
				}
			})
		})
	}
}

func TestCaptureFeedbackSkipsErrorSamplingAndBeforeSend(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts sentry.ClientOptions
	}{
		{
			name: "SampleRate drops errors",
			opts: sentry.ClientOptions{SampleRate: new(0.0)},
		},
		{
			name: "BeforeSend drops errors",
			opts: sentry.ClientOptions{
				BeforeSend: func(*sentry.Event, *sentry.EventHint) *sentry.Event { return nil },
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
				sentry.CaptureMessage(f.Context, "dropped")
				sentry.CaptureFeedback(f.Context, &sentry.Feedback{Message: "kept"})

				if diff := cmp.Diff([]sentry.Context{{"message": "kept"}}, sentFeedback(f)); diff != "" {
					t.Errorf("feedback contexts (-want +got):\n%s", diff)
				}
				if got := len(f.Events()); got != 0 {
					t.Errorf("sent %d error events, want 0", got)
				}
			}, sentrytest.WithClientOptions(tt.opts))
		})
	}
}

func TestCaptureFeedbackBeforeSendFeedback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		hook func(*sentry.Event, *sentry.EventHint) *sentry.Event
		want []sentry.Context // nil when the feedback should be dropped
	}{
		{
			name: "scrubs the email",
			hook: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
				delete(event.Contexts["feedback"], "contact_email")
				return event
			},
			want: []sentry.Context{{"message": "Please call me back."}},
		},
		{
			name: "drops the feedback",
			hook: func(*sentry.Event, *sentry.EventHint) *sentry.Event { return nil },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
				id := sentry.CaptureFeedback(f.Context, &sentry.Feedback{
					Message:      "Please call me back.",
					ContactEmail: "jane@example.com",
				})

				if diff := cmp.Diff(tt.want, sentFeedback(f)); diff != "" {
					t.Errorf("feedback contexts (-want +got):\n%s", diff)
				}
				if dropped := tt.want == nil; (id == "") != dropped {
					t.Errorf("CaptureFeedback returned %q, want an ID only when the feedback is sent", id)
				}
			}, sentrytest.WithClientOptions(sentry.ClientOptions{BeforeSendFeedback: tt.hook}))
		})
	}
}

func TestCaptureFeedbackKeepsLastEventID(t *testing.T) {
	t.Parallel()

	sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
		errorID := sentry.CaptureMessage(f.Context, "checkout failed")
		sentry.CaptureFeedback(f.Context, &sentry.Feedback{
			Message:           "I was charged twice.",
			AssociatedEventID: errorID,
		})

		if got := sentry.LastEventID(f.Context); got != errorID {
			t.Errorf("LastEventID = %q, want the error's ID %q", got, errorID)
		}
	})
}

func TestCaptureFeedbackAppliesScope(t *testing.T) {
	t.Parallel()

	sentrytest.Run(t, func(t *testing.T, f *sentrytest.Fixture) {
		f.Scope.SetTag("plan", "pro")
		f.Scope.SetUser(sentry.User{ID: "42"})
		f.Scope.AddEventProcessor(func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			event.Tags["processed"] = "yes"
			return event
		})

		sentry.CaptureFeedback(f.Context, &sentry.Feedback{Message: "Upgrade worked."})
		f.Flush()

		sent := f.Transport.Feedback()[0]
		want := map[string]string{"plan": "pro", "processed": "yes"}
		if diff := cmp.Diff(want, sent.Tags); diff != "" {
			t.Errorf("tags (-want +got):\n%s", diff)
		}
		if got := sent.User.ID; got != "42" {
			t.Errorf("user ID = %q, want 42", got)
		}
	})
}

// TestCaptureFeedbackDefaultTransport checks the envelope that the default HTTP
// transport sends for feedback.
func TestCaptureFeedbackDefaultTransport(t *testing.T) {
	t.Parallel()

	bodies := make(chan []byte, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		bodies <- body
	}))
	defer srv.Close()

	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn: strings.Replace(srv.URL, "//", "//public@", 1) + "/1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	ctx := sentry.ContextWithClient(context.Background(), client)
	id := sentry.CaptureFeedback(ctx, &sentry.Feedback{Message: "Sent over HTTP."})
	if !testutils.FlushWithTimeout(client, testutils.FlushTimeout()) {
		t.Fatal("flush timed out")
	}

	var body []byte
	select {
	case body = <-bodies:
	case <-time.After(testutils.FlushTimeout()):
		t.Fatal("the server never received an envelope")
	}

	// An envelope is a header line followed by an item header and its payload.
	lines := bytes.SplitN(body, []byte("\n"), 4)
	if len(lines) < 3 {
		t.Fatalf("malformed envelope: %q", body)
	}
	var item struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(lines[1], &item); err != nil {
		t.Fatal(err)
	}
	var payload struct {
		EventID  string                    `json:"event_id"`
		Type     string                    `json:"type"`
		Contexts map[string]map[string]any `json:"contexts"`
	}
	if err := json.Unmarshal(lines[2], &payload); err != nil {
		t.Fatal(err)
	}

	got := []any{item.Type, payload.Type, payload.EventID, payload.Contexts["feedback"]["message"]}
	want := []any{"feedback", "feedback", string(id), "Sent over HTTP."}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("item type, payload type, event ID, message (-want +got):\n%s", diff)
	}
}

// blockingTransport is an asynchronous transport whose SendEnvelope waits until
// released, which shows whether delivery runs on the caller's goroutine.
type blockingTransport struct {
	release chan struct{}
	sent    chan *protocol.Envelope
}

func (t *blockingTransport) Configure(sentry.ClientOptions) {}

func (t *blockingTransport) SendEnvelope(ctx context.Context, envelope *protocol.Envelope) error {
	select {
	case <-t.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	t.sent <- envelope
	return nil
}

func (t *blockingTransport) Flush(context.Context) bool { return true }

func (t *blockingTransport) Close() {}

// TestCaptureFeedbackDoesNotBlockOnDelivery checks that feedback is buffered by
// the telemetry processor, so a slow transport does not block the caller.
func TestCaptureFeedbackDoesNotBlockOnDelivery(t *testing.T) {
	t.Parallel()

	transport := &blockingTransport{release: make(chan struct{}), sent: make(chan *protocol.Envelope, 1)}
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:       "https://public@example.com/1",
		Transport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var once sync.Once
	release := func() { once.Do(func() { close(transport.release) }) }
	defer release()

	ctx := sentry.ContextWithClient(context.Background(), client)
	captured := make(chan sentry.EventID, 1)
	go func() { captured <- sentry.CaptureFeedback(ctx, &sentry.Feedback{Message: "Still waiting."}) }()
	select {
	case id := <-captured:
		if id == "" {
			t.Fatal("CaptureFeedback returned no ID")
		}
	case <-time.After(testutils.FlushTimeout()):
		t.Fatal("CaptureFeedback waited for the transport")
	}

	release()
	select {
	case envelope := <-transport.sent:
		if got := envelope.Items[0].Header.Type; got != protocol.EnvelopeItemTypeFeedback {
			t.Errorf("item type = %q, want %q", got, protocol.EnvelopeItemTypeFeedback)
		}
	case <-time.After(testutils.FlushTimeout()):
		t.Fatal("the feedback never reached the transport")
	}
}

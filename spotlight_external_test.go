package sentry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/internal/sentrytest"
	"github.com/getsentry/sentry-go/protocol"
	"github.com/getsentry/sentry-go/report"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

// spotlightServer records the types of the items it gets.
type spotlightServer struct {
	*httptest.Server
	mu    sync.Mutex
	types []string
}

func newSpotlightServer(t *testing.T, status int) *spotlightServer {
	t.Helper()
	server := &spotlightServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		server.mu.Lock()
		defer server.mu.Unlock()
		for i, line := range strings.Split(string(body), "\n") {
			var header struct{ Type string }
			if i%2 == 1 && json.Unmarshal([]byte(line), &header) == nil {
				server.types = append(server.types, header.Type)
			}
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *spotlightServer) itemTypes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.types
}

func captureErrorAndTransaction(ctx context.Context) {
	ctx, transaction := sentry.StartSpan(ctx, "transaction")
	_, child := sentry.StartSpan(ctx, "child")
	sentry.CaptureError(ctx, errors.New("error"))
	child.Finish()
	transaction.Finish()
}

func TestResolveSpotlightURL(t *testing.T) {
	const defaultURL, envURL, optionURL = "http://localhost:8969/stream", "http://localhost:1234/stream/a/b", "https://option.test/stream"
	sentry.SpotlightLogger.SetOutput(io.Discard)
	defer sentry.SpotlightLogger.SetOutput(os.Stderr)

	for _, tt := range []struct{ option, env, want string }{
		{"", "", ""},
		{"", "true", defaultURL},
		{"", " YES ", defaultURL},
		{"", "off", ""},
		{"", envURL, envURL},
		{"", "not a url", ""},
		{"", "localhost:8969", ""},
		{"true", "", defaultURL},
		{"true", "false", defaultURL},
		{"true", "1", defaultURL},
		{"true", envURL, envURL},
		{"false", envURL, ""},
		{optionURL, envURL, optionURL},
		{optionURL, "false", optionURL},
		{"not a url", envURL, envURL},
	} {
		t.Run(tt.option+"/"+tt.env, func(t *testing.T) {
			t.Setenv("SENTRY_SPOTLIGHT", tt.env)
			if diff := cmp.Diff(tt.want, sentry.ResolveSpotlightURL(tt.option)); diff != "" {
				t.Errorf("URL mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSpotlight(t *testing.T) {
	both := []string{"event", "transaction"}
	unsampled := []report.DiscardedEvent{
		{Reason: report.ReasonSampleRate, Category: "error", Quantity: 1},
		{Reason: report.ReasonSampleRate, Category: "transaction", Quantity: 1},
		{Reason: report.ReasonSampleRate, Category: "span", Quantity: 2},
	}

	for _, tt := range []struct {
		name          string
		options       sentry.ClientOptions
		wantSentry    int // Errors and transactions
		wantSpotlight []string
		wantDiscarded []report.DiscardedEvent
	}{
		{
			name:          "sampled",
			options:       sentry.ClientOptions{TracesSampleRate: new(1.0)},
			wantSentry:    2,
			wantSpotlight: both,
		},
		{
			name:          "unsampled",
			options:       sentry.ClientOptions{SampleRate: new(0.0), TracesSampleRate: new(0.0)},
			wantSpotlight: both,
			wantDiscarded: unsampled,
		},
		{
			name: "unsampled and dropped by hooks",
			options: sentry.ClientOptions{
				SampleRate:            new(0.0),
				TracesSampleRate:      new(0.0),
				BeforeSend:            func(*sentry.Event, *sentry.EventHint) *sentry.Event { return nil },
				BeforeSendTransaction: func(*sentry.Transaction, *sentry.EventHint) *sentry.Transaction { return nil },
			},
			wantDiscarded: unsampled,
		},
		{
			name:          "without a traces sample rate",
			options:       sentry.ClientOptions{},
			wantSentry:    1,
			wantSpotlight: both,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := newSpotlightServer(t, http.StatusOK)
			tt.options.Spotlight = server.URL
			f := sentrytest.NewFixture(t, sentrytest.WithClientOptions(tt.options))

			captureErrorAndTransaction(f.Context)
			f.Flush()

			if diff := cmp.Diff(tt.wantSpotlight, server.itemTypes()); diff != "" {
				t.Errorf("Spotlight items mismatch (-want +got):\n%s", diff)
			}
			if got := len(f.Transport.Events()) + len(f.Transport.Transactions()); got != tt.wantSentry {
				t.Errorf("Sentry got %d items, want %d", got, tt.wantSentry)
			}
			byCategory := cmpopts.SortSlices(func(a, b report.DiscardedEvent) bool { return a.Category < b.Category })
			if diff := cmp.Diff(tt.wantDiscarded, discardedEvents(t, f), byCategory); diff != "" {
				t.Errorf("client report mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func discardedEvents(t *testing.T, f *sentrytest.Fixture) (events []report.DiscardedEvent) {
	t.Helper()
	for _, envelope := range f.Envelopes() {
		for _, item := range envelope.Items {
			if item.Header.Type != protocol.EnvelopeItemTypeClientReport {
				continue
			}
			var clientReport report.ClientReport
			if err := json.Unmarshal(item.Payload, &clientReport); err != nil {
				t.Fatal(err)
			}
			events = append(events, clientReport.DiscardedEvents...)
		}
	}
	return events
}

func TestSpotlight_NoSamplingDecisionWithoutTracesSampleRate(t *testing.T) {
	server := newSpotlightServer(t, http.StatusOK)
	f := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{Spotlight: server.URL}))

	_, span := sentry.StartSpan(f.Context, "transaction")
	if want, got := span.TraceID.String()+"-"+span.SpanID.String(), span.ToSentryTrace(); got != want {
		t.Errorf("sentry-trace = %q, want %q", got, want)
	}
	if baggage := span.ToBaggage(); strings.Contains(baggage, "sentry-sampled") || strings.Contains(baggage, "sentry-sample_rate") {
		t.Errorf("baggage has a sampling decision: %q", baggage)
	}

	_, continued := sentry.StartSpan(f.Context, "continued", sentry.ContinueFromHeaders("bc6d53f15eb88f4320054569b8c553d4-b72fa28504b07285-1", ""))
	continued.Finish()
	f.Flush()

	if diff := cmp.Diff([]string{"transaction"}, server.itemTypes()); diff != "" {
		t.Errorf("Spotlight items mismatch (-want +got):\n%s", diff)
	}
	if got := len(f.Transport.Transactions()); got != 0 {
		t.Errorf("Sentry got %d transactions, want none", got)
	}
}

func TestSpotlight_WithoutDsn(t *testing.T) {
	t.Setenv("SENTRY_DSN", "")
	server := newSpotlightServer(t, http.StatusOK)
	client, err := sentry.NewClient(sentry.ClientOptions{TracesSampleRate: new(1.0), Spotlight: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	captureErrorAndTransaction(sentry.ContextWithClient(context.Background(), client))
	client.Close()

	if diff := cmp.Diff([]string{"event", "transaction"}, server.itemTypes(), cmpopts.SortSlices(strings.Compare)); diff != "" {
		t.Errorf("Spotlight items mismatch (-want +got):\n%s", diff)
	}
}

func TestSpotlight_FailuresAreLoggedOnce(t *testing.T) {
	stopped := newSpotlightServer(t, http.StatusOK)
	stopped.Close()

	for name, serverURL := range map[string]string{
		"unreachable":  stopped.URL,
		"error status": newSpotlightServer(t, http.StatusInternalServerError).URL,
	} {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			sentry.SpotlightLogger.SetOutput(&output)
			defer sentry.SpotlightLogger.SetOutput(os.Stderr)
			f := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{Spotlight: serverURL}))

			for range 3 {
				sentry.CaptureError(f.Context, errors.New("error"))
			}
			f.Flush()

			if got := strings.Count(output.String(), "Can't send to Spotlight"); got != 1 {
				t.Errorf("got %d warnings, want 1:\n%s", got, output.String())
			}
			if got := len(f.Events()); got != 3 {
				t.Errorf("Sentry got %d events, want 3", got)
			}
		})
	}
}

func TestSpotlight_HangingServerDoesNotOutliveFlush(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	f := sentrytest.NewFixture(t, sentrytest.WithClientOptions(sentry.ClientOptions{Spotlight: server.URL}))

	sentry.CaptureError(f.Context, errors.New("error"))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	flushed := f.Client.Flush(ctx)

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Flush took %v", elapsed)
	}
	if !flushed || len(f.Events()) != 1 {
		t.Errorf("Flush returned %v and Sentry got %d events, want true and 1", flushed, len(f.Events()))
	}
}

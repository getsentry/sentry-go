package sentry

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/getsentry/sentry-go/internal/debuglog"
	"github.com/getsentry/sentry-go/internal/telemetry"
	"github.com/getsentry/sentry-go/internal/util"
	"github.com/getsentry/sentry-go/protocol"
)

const (
	defaultSpotlightURL = "http://localhost:8969/stream"
	spotlightTimeout    = 2 * time.Second
	// spotlightPause is how long envelopes are dropped after the server was unreachable.
	spotlightPause = time.Second
)

// spotlightSetting is a parsed option or environment variable. An empty url means the default.
type spotlightSetting struct {
	isSet, enabled bool
	url            string
}

// resolveSpotlightURL returns the URL to send envelopes to, or "" if Spotlight is off.
func resolveSpotlightURL(option string) string {
	env := parseSpotlight("SENTRY_SPOTLIGHT", os.Getenv("SENTRY_SPOTLIGHT"))
	setting := parseSpotlight("ClientOptions.Spotlight", option)
	if !setting.isSet {
		setting = env
	}
	if !setting.enabled {
		return ""
	}
	return cmp.Or(setting.url, env.url, defaultSpotlightURL)
}

func parseSpotlight(source, value string) spotlightSetting {
	value = strings.TrimSpace(value)
	switch strings.ToLower(value) {
	case "":
		return spotlightSetting{}
	case "true", "t", "y", "yes", "on", "1":
		return spotlightSetting{isSet: true, enabled: true}
	case "false", "f", "n", "no", "off", "0":
		return spotlightSetting{isSet: true}
	}
	if u, err := url.Parse(value); err != nil || u.Host == "" {
		spotlightLogger.Printf("Ignoring %s=%q: want true, false, or a URL", source, value)
		return spotlightSetting{}
	}
	return spotlightSetting{isSet: true, enabled: true, url: value}
}

// spotlightLogger is separate from debuglog because developers have to see
// these messages without debug mode.
var spotlightLogger = log.New(os.Stderr, "[Sentry] ", log.LstdFlags)

// spotlight sends copies of envelopes to a local server from its own goroutine,
// so that the server can't affect delivery to Sentry. A nil *spotlight is off.
type spotlight struct {
	url    string
	client *http.Client
	queue  chan spotlightJob
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// spotlightJob is an envelope, an item to encode as one, or a request to close flushed.
type spotlightJob struct {
	envelope *protocol.Envelope
	item     telemetry.EnvelopeConvertible
	flushed  chan struct{}
}

func newSpotlight(serverURL string, options ClientOptions) *spotlight {
	s := &spotlight{
		url:    serverURL,
		client: newHTTPSender(nil, options, spotlightTimeout).client,
		queue:  make(chan spotlightJob, defaultBufferSize),
		done:   make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	go s.run()
	return s
}

func (s *spotlight) enqueue(job spotlightJob) {
	select {
	case s.queue <- job:
	default:
		debuglog.Println("Envelope for Spotlight dropped: queue full")
	}
}

// flush waits until everything queued before it has been handled.
func (s *spotlight) flush(ctx context.Context) {
	if s == nil {
		return
	}
	flushed := make(chan struct{})
	select {
	case s.queue <- spotlightJob{flushed: flushed}:
	case <-ctx.Done():
		return
	case <-s.done:
		return
	}
	select {
	case <-flushed:
	case <-ctx.Done():
	case <-s.done:
	}
}

func (s *spotlight) close() {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), spotlightTimeout)
	defer cancel()
	s.flush(ctx)
	s.cancel()
	<-s.done
}

func (s *spotlight) run() {
	defer close(s.done)
	var failing bool
	var pausedUntil time.Time
	for {
		var job spotlightJob
		select {
		case <-s.ctx.Done():
			return
		case job = <-s.queue:
		}
		if job.flushed != nil {
			close(job.flushed)
			continue
		}
		if time.Now().Before(pausedUntil) {
			continue
		}

		unreachable, err := s.send(job)
		if s.ctx.Err() != nil {
			return
		}
		if unreachable {
			pausedUntil = time.Now().Add(spotlightPause)
		}
		if err != nil && !failing {
			spotlightLogger.Printf("Can't send to Spotlight at %s, further failures aren't logged: %v", s.url, err)
		}
		failing = err != nil
	}
}

func (s *spotlight) send(job spotlightJob) (unreachable bool, err error) {
	envelope := job.envelope
	if job.item != nil {
		if envelope, err = job.item.ToEnvelope(); err != nil {
			return false, err
		}
		envelope.Header.SentAt = time.Now()
	}
	var body bytes.Buffer
	if _, err := envelope.WriteTo(&body); err != nil {
		return false, err
	}

	ctx, cancel := context.WithTimeout(s.ctx, spotlightTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, &body)
	if err != nil {
		return false, err
	}
	request.Header.Set("Content-Type", "application/x-sentry-envelope")
	response, err := s.client.Do(request)
	if err != nil {
		// The URL is already in the log message.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return true, err
	}
	defer response.Body.Close()
	_, _ = io.CopyN(io.Discard, response.Body, util.MaxDrainResponseBytes)
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return false, fmt.Errorf("unexpected status %s", response.Status)
	}
	return false, nil
}

// spotlightTransport copies what its transport gets to Spotlight.
type spotlightTransport struct {
	Transport
	spotlight *spotlight
}

func (t spotlightTransport) SendEnvelope(ctx context.Context, envelope *protocol.Envelope) error {
	err := t.Transport.SendEnvelope(ctx, envelope)
	if errors.Is(err, ErrTransportQueueFull) {
		return err // The caller sends it again.
	}
	// Client reports are about delivery to Sentry.
	items := slices.DeleteFunc(slices.Clone(envelope.Items), func(item *protocol.EnvelopeItem) bool {
		return item.Header.Type == protocol.EnvelopeItemTypeClientReport
	})
	if len(items) > 0 {
		t.spotlight.enqueue(spotlightJob{envelope: protocol.NewEnvelope(envelope.Header, items...)})
	}
	return err
}

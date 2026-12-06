package sentry

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/getsentry/sentry-go/internal/debuglog"
	"github.com/getsentry/sentry-go/internal/ratelimit"
	"github.com/getsentry/sentry-go/internal/telemetry"
	"github.com/getsentry/sentry-go/internal/util"
	"github.com/getsentry/sentry-go/protocol"
	"github.com/getsentry/sentry-go/report"
)

const (
	apiVersion = 7

	defaultTimeout    = time.Second * 30
	defaultBufferSize = 1000
)

var (
	ErrTransportQueueFull = telemetry.ErrQueueFull
	ErrTransportClosed    = errors.New("transport is closed")
	ErrInvalidEnvelope    = errors.New("invalid envelope: missing header or items")
)

// Transport delivers envelopes prepared by the telemetry processor.
// Implementations may send immediately or enqueue envelopes for delivery and
// must be safe for concurrent use.
type Transport interface {
	// Configure initializes the transport before use. NewClient calls it once
	// with resolved options; wrappers must forward it to their transport.
	Configure(options ClientOptions)
	// SendEnvelope returns an error only when rejecting an envelope. The caller
	// records rejected items; built-in transports record losses after acceptance.
	// A nil error does not guarantee delivery. Implementations must return
	// promptly once ctx is done.
	SendEnvelope(ctx context.Context, envelope *protocol.Envelope) error
	// FlushWithContext waits for pending delivery attempts until ctx is canceled.
	// It must return false if ctx is done before they complete, including
	// attempts that SendEnvelope made inline with the same ctx.
	FlushWithContext(ctx context.Context) bool
	// Close releases transport resources.
	Close()
}

func getProxyConfig(httpProxy, httpsProxy string) func(*http.Request) (*url.URL, error) {
	if len(httpsProxy) > 0 {
		return func(*http.Request) (*url.URL, error) {
			return url.Parse(httpsProxy)
		}
	}

	if len(httpProxy) > 0 {
		return func(*http.Request) (*url.URL, error) {
			return url.Parse(httpProxy)
		}
	}

	return http.ProxyFromEnvironment
}

func getTLSConfig(options ClientOptions) *tls.Config {
	if options.CaCerts != nil {
		return &tls.Config{
			RootCAs:    options.CaCerts,
			MinVersion: tls.VersionTLS12,
		}
	}

	return nil
}

func getSentryRequestFromEnvelope(ctx context.Context, dsn *protocol.Dsn, envelope *protocol.Envelope) (r *http.Request, err error) {
	defer func() {
		if r != nil {
			var sdkName, sdkVersion string
			if envelope.Header.Sdk != nil {
				sdkVersion = envelope.Header.Sdk.Version
				sdkName = envelope.Header.Sdk.Name
			}

			r.Header.Set("User-Agent", fmt.Sprintf("%s/%s", sdkName, sdkVersion))
			r.Header.Set("Content-Type", "application/x-sentry-envelope")

			auth := fmt.Sprintf("Sentry sentry_version=%d, "+
				"sentry_client=%s/%s, sentry_key=%s", apiVersion, sdkName, sdkVersion, dsn.GetPublicKey())

			if dsn.GetSecretKey() != "" {
				auth = fmt.Sprintf("%s, sentry_secret=%s", auth, dsn.GetSecretKey())
			}

			r.Header.Set("X-Sentry-Auth", auth)
		}
	}()

	var buf bytes.Buffer
	_, err = envelope.WriteTo(&buf)
	if err != nil {
		return nil, err
	}

	return http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		dsn.GetAPIURL().String(),
		&buf,
	)
}

func categoryFromEnvelope(envelope *protocol.Envelope) ratelimit.Category {
	if envelope == nil || len(envelope.Items) == 0 {
		return ratelimit.CategoryAll
	}

	for _, item := range envelope.Items {
		if item == nil || item.Header == nil {
			continue
		}

		switch item.Header.Type {
		case protocol.EnvelopeItemTypeEvent:
			return ratelimit.CategoryError
		case protocol.EnvelopeItemTypeTransaction:
			return ratelimit.CategoryTransaction
		case protocol.EnvelopeItemTypeCheckIn:
			return ratelimit.CategoryMonitor
		case protocol.EnvelopeItemTypeFeedback:
			return ratelimit.CategoryFeedback
		case protocol.EnvelopeItemTypeLog:
			return ratelimit.CategoryLog
		case protocol.EnvelopeItemTypeTraceMetric:
			return ratelimit.CategoryTraceMetric
		case protocol.EnvelopeItemTypeAttachment, protocol.EnvelopeItemTypeClientReport:
			continue
		default:
			return ratelimit.CategoryAll
		}
	}

	return ratelimit.CategoryAll
}

// markSyncDelivery tells the configuring client that events must be sent inline.
func (o ClientOptions) markSyncDelivery() {
	if o.syncDelivery != nil {
		*o.syncDelivery = true
	}
}

func validEnvelope(envelope *protocol.Envelope) bool {
	if envelope == nil || envelope.Header == nil || len(envelope.Items) == 0 {
		return false
	}
	for _, item := range envelope.Items {
		if item == nil || item.Header == nil {
			return false
		}
	}
	return true
}

// httpSender holds the delivery state shared by HTTPSyncTransport and HTTPTransport.
type httpSender struct {
	dsn       *protocol.Dsn
	client    *http.Client
	transport http.RoundTripper
	recorder  *report.Aggregator

	mu     sync.RWMutex
	limits ratelimit.Map
}

func newHTTPSender(dsn *protocol.Dsn, options ClientOptions, timeout time.Duration) *httpSender {
	sender := &httpSender{
		limits:   make(ratelimit.Map),
		dsn:      dsn,
		recorder: options.recorder,
	}

	if options.HTTPTransport != nil {
		sender.transport = options.HTTPTransport
	} else {
		sender.transport = &http.Transport{
			Proxy:           getProxyConfig(options.HTTPProxy, options.HTTPSProxy),
			TLSClientConfig: getTLSConfig(options),
		}
	}

	if options.HTTPClient != nil {
		sender.client = options.HTTPClient
	} else {
		sender.client = &http.Client{
			Transport: sender.transport,
			Timeout:   timeout,
		}
	}

	return sender
}

// HTTPSyncTransport is a blocking implementation of Transport.
//
// Clients using this transport will send requests to Sentry and
// block until a response is returned.
//
// The blocking behavior is useful in a limited set of use cases. For example,
// use it when deploying code to a Function as a Service ("Serverless")
// platform, where any work happening in a background goroutine is not
// guaranteed to execute.
//
// For most cases, prefer HTTPTransport.
type HTTPSyncTransport struct {
	*httpSender

	// ctx bounds in-flight requests and is canceled by Close.
	ctx    context.Context
	cancel context.CancelFunc

	Timeout time.Duration
}

// NewHTTPSyncTransport creates a blocking HTTP transport.
func NewHTTPSyncTransport() *HTTPSyncTransport {
	return &HTTPSyncTransport{Timeout: defaultTimeout}
}

// Configure initializes the transport with the client's options before use.
func (t *HTTPSyncTransport) Configure(options ClientOptions) {
	options.markSyncDelivery()
	t.ctx, t.cancel = context.WithCancel(context.Background())
	dsn, err := protocol.NewDsn(options.Dsn)
	t.httpSender = newHTTPSender(dsn, options, t.Timeout)
	if err != nil || dsn == nil {
		debuglog.Printf("Transport is disabled: invalid dsn: %v", err)
	}
}

// Close cancels in-flight requests and rejects later sends.
func (t *HTTPSyncTransport) Close() {
	if t.cancel != nil {
		t.cancel()
	}
}

func (t *HTTPSyncTransport) SendEnvelope(ctx context.Context, envelope *protocol.Envelope) error {
	if t.httpSender == nil || t.dsn == nil {
		return nil
	}
	if t.ctx.Err() != nil {
		return ErrTransportClosed
	}
	ctx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()
	defer context.AfterFunc(t.ctx, cancel)()

	if !validEnvelope(envelope) {
		return ErrInvalidEnvelope
	}

	debuglog.Printf(
		"Sending %s to %s project: %s",
		util.EnvelopeIdentifier(envelope),
		t.dsn.GetHost(),
		t.dsn.GetProjectID(),
	)
	t.send(ctx, envelope, telemetry.DiscardFrom(ctx))
	return nil
}

// FlushWithContext reports whether ctx is still live.
//
// Sends block on the sync transport, so when ctx deadline is reached, it
// indicates that Flush did not succeed.
func (t *HTTPSyncTransport) FlushWithContext(ctx context.Context) bool {
	return ctx.Err() == nil
}

// HTTPTransport is the default, non-blocking, implementation of Transport.
//
// Clients using this transport will enqueue requests in a queue and return to
// the caller before any network communication has happened. Requests are sent
// to Sentry sequentially from a background goroutine.
type HTTPTransport struct {
	*httpSender

	queue chan queuedEnvelope

	// ctx bounds in-flight requests and is canceled by Close.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	wg     sync.WaitGroup

	flushRequest chan flushRequest

	closeMu sync.RWMutex

	// Size of the transport buffer, in envelopes. Defaults to 1000.
	BufferSize int
	// HTTP Client request timeout. Defaults to 30 seconds.
	Timeout time.Duration

	startOnce sync.Once
	closeOnce sync.Once
}

type flushRequest struct {
	ctx  context.Context
	done chan struct{}
}

// NewHTTPTransport creates an asynchronous HTTP transport with a bounded queue.
// NewClient configures it before use.
func NewHTTPTransport() *HTTPTransport {
	return &HTTPTransport{
		BufferSize: defaultBufferSize,
		Timeout:    defaultTimeout,
	}
}

// Configure initializes the transport with the client's options before use.
func (t *HTTPTransport) Configure(options ClientOptions) {
	t.done = make(chan struct{})
	dsn, err := protocol.NewDsn(options.Dsn)
	t.httpSender = newHTTPSender(dsn, options, t.Timeout)
	if err != nil || dsn == nil {
		debuglog.Printf("Transport is disabled: invalid dsn: %v", err)
		return
	}
	t.queue = make(chan queuedEnvelope, t.BufferSize)
	t.flushRequest = make(chan flushRequest)
	t.start()
}

func (t *HTTPTransport) start() {
	t.startOnce.Do(func() {
		t.ctx, t.cancel = context.WithCancel(context.Background())
		t.wg.Add(1)
		go t.worker()
	})
}

// SendEnvelope enqueues envelope without waiting for queue space.
func (t *HTTPTransport) SendEnvelope(ctx context.Context, envelope *protocol.Envelope) error {
	if t.httpSender == nil || t.dsn == nil {
		return nil
	}
	t.closeMu.RLock()
	defer t.closeMu.RUnlock()

	select {
	case <-t.done:
		return ErrTransportClosed
	default:
	}

	if !validEnvelope(envelope) {
		return ErrInvalidEnvelope
	}

	discard := telemetry.DiscardFrom(ctx)
	category := categoryFromEnvelope(envelope)
	if t.isRateLimited(category) {
		discard.Record(t.recorder, report.ReasonRateLimitBackoff)
		return nil
	}

	identifier := util.EnvelopeIdentifier(envelope)

	select {
	case <-t.done:
		return ErrTransportClosed
	case t.queue <- queuedEnvelope{envelope, discard}:
		debuglog.Printf(
			"Sending %s to %s project: %s",
			identifier,
			t.dsn.GetHost(),
			t.dsn.GetProjectID(),
		)
		return nil
	default:
		return ErrTransportQueueFull
	}
}

func (t *HTTPTransport) FlushWithContext(ctx context.Context) bool {
	if t.httpSender == nil || t.dsn == nil {
		return true
	}
	t.closeMu.RLock()
	defer t.closeMu.RUnlock()

	if ctx.Err() != nil || t.ctx.Err() != nil {
		return false
	}
	flushResponse := make(chan struct{})
	select {
	case <-t.ctx.Done():
		debuglog.Println("Failed to flush, transport is closed.")
		return false
	case t.flushRequest <- flushRequest{ctx: ctx, done: flushResponse}:
		select {
		case <-flushResponse:
			if ctx.Err() != nil || t.ctx.Err() != nil {
				return false
			}
			debuglog.Println("Buffer flushed successfully.")
			return true
		case <-t.ctx.Done():
			debuglog.Println("Failed to flush, transport is closed.")
			return false
		case <-ctx.Done():
			debuglog.Println("Failed to flush, buffer timed out.")
			return false
		}
	case <-ctx.Done():
		debuglog.Println("Failed to flush, buffer timed out.")
		return false
	}
}

func (t *HTTPTransport) Close() {
	t.closeOnce.Do(func() {
		if t.cancel != nil {
			t.cancel()
		}
		t.closeMu.Lock()
		defer t.closeMu.Unlock()

		if t.done != nil {
			close(t.done)
		}
		t.wg.Wait()
	})
}

func (t *HTTPTransport) worker() {
	defer t.wg.Done()

	for t.ctx.Err() == nil {
		select {
		case <-t.ctx.Done():
			return
		case queued, open := <-t.queue:
			if !open {
				return
			}
			t.sendEnvelopeHTTP(queued)
		case flushRequest, open := <-t.flushRequest:
			if !open {
				return
			}
			t.drainQueue(flushRequest.ctx)
			close(flushRequest.done)
		}
	}
}

func (t *HTTPTransport) drainQueue(ctx context.Context) {
	for ctx.Err() == nil && t.ctx.Err() == nil {
		select {
		case queued, open := <-t.queue:
			if !open {
				return
			}
			t.sendEnvelopeHTTP(queued)
		default:
			return
		}
	}
}

// queuedEnvelope is an accepted envelope and what dropping it discards.
type queuedEnvelope struct {
	envelope *protocol.Envelope
	discard  telemetry.Discard
}

func (t *HTTPTransport) sendEnvelopeHTTP(queued queuedEnvelope) {
	ctx, cancel := context.WithTimeout(t.ctx, t.Timeout)
	defer cancel()
	t.send(ctx, queued.envelope, queued.discard)
}

// send records every loss of an accepted envelope.
func (s *httpSender) send(ctx context.Context, envelope *protocol.Envelope, discard telemetry.Discard) {
	category := categoryFromEnvelope(envelope)
	if s.isRateLimited(category) {
		discard.Record(s.recorder, report.ReasonRateLimitBackoff)
		return
	}
	request, err := getSentryRequestFromEnvelope(ctx, s.dsn, envelope)
	if err != nil {
		debuglog.Printf("Failed to create request from envelope: %v", err)
		discard.Record(s.recorder, report.ReasonInternalError)
		return
	}

	identifier := util.EnvelopeIdentifier(envelope)
	result, err := util.DoSendRequest(s.client, request, identifier)
	if err != nil {
		debuglog.Printf("HTTP request failed: %v", err)
		discard.Record(s.recorder, report.ReasonNetworkError)
		return
	}
	if result.IsSendError() {
		discard.Record(s.recorder, report.ReasonSendError)
	}

	s.mu.Lock()
	s.limits.Merge(result.Limits)
	s.mu.Unlock()
}

func (s *httpSender) isRateLimited(category ratelimit.Category) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	limited := s.limits.IsRateLimited(category)
	if limited {
		debuglog.Printf("Rate limited for category %q until %v", category, s.limits.Deadline(category))
	}
	return limited
}

// NoopTransport is a transport implementation that drops all events.
// Used internally when an empty or invalid DSN is provided.
type NoopTransport struct{}

func NewNoopTransport() *NoopTransport {
	debuglog.Println("Transport initialized with invalid DSN. Using NoopTransport. No events will be delivered.")
	return &NoopTransport{}
}

func (t *NoopTransport) Configure(_ ClientOptions) {}

func (t *NoopTransport) SendEnvelope(_ context.Context, _ *protocol.Envelope) error {
	debuglog.Println("Envelope dropped due to NoopTransport usage.")
	return nil
}

func (t *NoopTransport) FlushWithContext(_ context.Context) bool {
	return true
}

func (t *NoopTransport) Close() {
	// Nothing to close
}

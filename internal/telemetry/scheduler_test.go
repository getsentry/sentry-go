package telemetry

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/getsentry/sentry-go/internal/protocol"
	"github.com/getsentry/sentry-go/internal/ratelimit"
	"github.com/getsentry/sentry-go/internal/testutils"
	reportpkg "github.com/getsentry/sentry-go/report"
)

type testTelemetryItem struct {
	id       int
	data     string
	category ratelimit.Category
}

func (t *testTelemetryItem) ToEnvelopeItem() (*protocol.EnvelopeItem, error) {
	payload := `{"message": "` + t.data + `"}`
	return &protocol.EnvelopeItem{
		Header: &protocol.EnvelopeItemHeader{
			Type: protocol.EnvelopeItemTypeEvent,
		},
		Payload: []byte(payload),
	}, nil
}

func (t *testTelemetryItem) ToEnvelope(header *protocol.EnvelopeHeader) (*protocol.Envelope, error) {
	item, err := t.ToEnvelopeItem()
	if err != nil {
		return nil, err
	}
	return protocol.NewEnvelope(header, item), nil
}

func (t *testTelemetryItem) GetCategory() ratelimit.Category {
	if t.category != "" {
		return t.category
	}
	return ratelimit.CategoryError
}

func (t *testTelemetryItem) GetEventID() string {
	return t.data
}

func (t *testTelemetryItem) GetSdkInfo() *protocol.SdkInfo {
	return &protocol.SdkInfo{
		Name:    "test",
		Version: "1.0.0",
	}
}

func (t *testTelemetryItem) GetDynamicSamplingContext() map[string]string {
	return nil
}

func (t *testTelemetryItem) MakeSerializationSafe() {}

type failingTransactionTelemetryItem struct {
	testTelemetryItem
	spanCount int
}

func (f *failingTransactionTelemetryItem) ToEnvelope(_ *protocol.EnvelopeHeader) (*protocol.Envelope, error) {
	return nil, errors.New("boom")
}

func (f *failingTransactionTelemetryItem) GetSpanCount() int {
	return f.spanCount
}

func TestNewTelemetryScheduler(t *testing.T) {
	transport := &testutils.MockTelemetryTransport{}
	dsn := &protocol.Dsn{}

	buffers := map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
		ratelimit.CategoryError: NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil),
	}

	sdkInfo := &protocol.SdkInfo{
		Name:    "test-sdk",
		Version: "1.0.0",
	}

	scheduler := NewScheduler(buffers, transport, dsn, func() *protocol.SdkInfo { return sdkInfo }, nil)

	if scheduler == nil {
		t.Fatal("Expected non-nil scheduler")
	}

	if len(scheduler.buffers) != 1 {
		t.Errorf("Expected 1 buffer, got %d", len(scheduler.buffers))
	}

	if scheduler.dsn != dsn {
		t.Error("Expected DSN to be set correctly")
	}

	if len(scheduler.currentCycle) == 0 {
		t.Error("Expected non-empty priority cycle")
	}

	criticalCount := 0
	mediumCount := 0
	for _, priority := range scheduler.currentCycle {
		switch priority {
		case ratelimit.PriorityCritical:
			criticalCount++
		case ratelimit.PriorityMedium:
			mediumCount++
		}
	}

	if criticalCount <= mediumCount {
		t.Errorf("Expected more critical priority slots (%d) than medium (%d)", criticalCount, mediumCount)
	}
}

func TestTelemetrySchedulerFlush(t *testing.T) {
	tests := []struct {
		name          string
		setupBuffers  func() map[ratelimit.Category]Buffer[protocol.TelemetryItem]
		addItems      func(buffers map[ratelimit.Category]Buffer[protocol.TelemetryItem])
		expectedCount int64
	}{
		{
			name: "single category with multiple items",
			setupBuffers: func() map[ratelimit.Category]Buffer[protocol.TelemetryItem] {
				return map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
					ratelimit.CategoryError: NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil),
				}
			},
			addItems: func(buffers map[ratelimit.Category]Buffer[protocol.TelemetryItem]) {
				for i := 1; i <= 5; i++ {
					buffers[ratelimit.CategoryError].Offer(&testTelemetryItem{id: i, data: "test"})
				}
			},
			expectedCount: 5,
		},
		{
			name: "empty buffers",
			setupBuffers: func() map[ratelimit.Category]Buffer[protocol.TelemetryItem] {
				return map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
					ratelimit.CategoryError: NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil),
				}
			},
			addItems: func(_ map[ratelimit.Category]Buffer[protocol.TelemetryItem]) {
			},
			expectedCount: 0,
		},
		{
			name: "multiple categories",
			setupBuffers: func() map[ratelimit.Category]Buffer[protocol.TelemetryItem] {
				return map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
					ratelimit.CategoryError:       NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil),
					ratelimit.CategoryTransaction: NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryTransaction, 10, OverflowPolicyDropOldest, 1, 0, nil),
					ratelimit.CategoryMonitor:     NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryMonitor, 10, OverflowPolicyDropOldest, 1, 0, nil),
				}
			},
			addItems: func(buffers map[ratelimit.Category]Buffer[protocol.TelemetryItem]) {
				i := 0
				for category, buffer := range buffers {
					buffer.Offer(&testTelemetryItem{id: i + 1, data: string(category), category: category})
					i++
				}
			},
			expectedCount: 3,
		},
		{
			name: "priority ordering - error and log",
			setupBuffers: func() map[ratelimit.Category]Buffer[protocol.TelemetryItem] {
				return map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
					ratelimit.CategoryError: NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil),
					ratelimit.CategoryLog:   NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryLog, 10, OverflowPolicyDropOldest, 100, 5*time.Second, nil),
				}
			},
			addItems: func(buffers map[ratelimit.Category]Buffer[protocol.TelemetryItem]) {
				buffers[ratelimit.CategoryError].Offer(&testTelemetryItem{id: 1, data: "error", category: ratelimit.CategoryError})
				// simulate a log item (will be batched)
				buffers[ratelimit.CategoryLog].Offer(&testTelemetryItem{id: 2, data: "log", category: ratelimit.CategoryLog})
			},
			expectedCount: 2,
		},
		{
			name: "priority ordering - error and metric",
			setupBuffers: func() map[ratelimit.Category]Buffer[protocol.TelemetryItem] {
				return map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
					ratelimit.CategoryError:       NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil),
					ratelimit.CategoryTraceMetric: NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryTraceMetric, 10, OverflowPolicyDropOldest, 100, 5*time.Second, nil),
				}
			},
			addItems: func(buffers map[ratelimit.Category]Buffer[protocol.TelemetryItem]) {
				buffers[ratelimit.CategoryError].Offer(&testTelemetryItem{id: 1, data: "error", category: ratelimit.CategoryError})
				// simulate a metric item (will be batched)
				buffers[ratelimit.CategoryTraceMetric].Offer(&testTelemetryItem{id: 2, data: "metric", category: ratelimit.CategoryTraceMetric})
			},
			expectedCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &testutils.MockTelemetryTransport{}
			dsn := &protocol.Dsn{}
			sdkInfo := &protocol.SdkInfo{Name: "test-sdk", Version: "1.0.0"}

			buffers := tt.setupBuffers()
			scheduler := NewScheduler(buffers, transport, dsn, func() *protocol.SdkInfo { return sdkInfo }, nil)

			tt.addItems(buffers)

			scheduler.Flush(time.Second)

			if transport.GetSendCount() != tt.expectedCount {
				t.Errorf("Expected %d items to be processed, got %d", tt.expectedCount, transport.GetSendCount())
			}

			for category, buffer := range buffers {
				if !buffer.IsEmpty() {
					t.Errorf("Expected buffer %s to be empty after flush", category)
				}
			}
		})
	}
}

type blockingTelemetryTransport struct {
	testutils.MockTelemetryTransport
	sendStarted chan struct{}
	resumeSend  chan struct{}
}

func (t *blockingTelemetryTransport) SendEnvelope(envelope *protocol.Envelope) error {
	close(t.sendStarted)
	<-t.resumeSend
	return t.MockTelemetryTransport.SendEnvelope(envelope)
}

func TestTelemetrySchedulerFlushWaitsForInFlightBatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		finish func(cancel context.CancelFunc, resume func())
		want   bool
	}{
		{"sent", func(_ context.CancelFunc, resume func()) { resume() }, true},
		{"canceled", func(cancel context.CancelFunc, _ func()) { cancel() }, false},
		{"timed out", func(_ context.CancelFunc, _ func()) { time.Sleep(time.Second) }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &blockingTelemetryTransport{
					sendStarted: make(chan struct{}),
					resumeSend:  make(chan struct{}),
				}
				buffer := NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil)
				scheduler := NewScheduler(map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
					ratelimit.CategoryError: buffer,
				}, transport, &protocol.Dsn{}, nil, nil)
				scheduler.Start()
				resume := sync.OnceFunc(func() { close(transport.resumeSend) })
				t.Cleanup(func() {
					resume()
					scheduler.Stop(testutils.FlushTimeout())
				})

				require.True(t, scheduler.Add(&testTelemetryItem{data: "in-flight"}))
				<-transport.sendStarted
				require.True(t, buffer.IsEmpty())

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				flushed := make(chan bool, 2)
				for range cap(flushed) {
					go func() { flushed <- scheduler.FlushWithContext(ctx) }()
				}
				synctest.Wait()
				require.Empty(t, flushed, "Flush returned before the batch reached the transport")

				tt.finish(cancel, resume)
				for range cap(flushed) {
					require.Equal(t, tt.want, <-flushed)
				}

				resume()
				require.True(t, scheduler.Flush(testutils.FlushTimeout()))
				require.Equal(t, int64(1), transport.GetSendCount())
			})
		})
	}
}

func TestTelemetrySchedulerFlushAlreadyCanceled(t *testing.T) {
	t.Parallel()

	transport := &testutils.MockTelemetryTransport{}
	scheduler := NewScheduler(nil, transport, &protocol.Dsn{}, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, scheduler.FlushWithContext(ctx))
	require.True(t, scheduler.Flush(testutils.FlushTimeout()))
}

func TestTelemetrySchedulerRateLimiting(t *testing.T) {
	transport := &testutils.MockTelemetryTransport{}
	dsn := &protocol.Dsn{}

	buffer := NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil)
	buffers := map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
		ratelimit.CategoryError: buffer,
	}
	// no log buffer used in simplified scheduler tests
	sdkInfo := &protocol.SdkInfo{Name: "test-sdk", Version: "1.0.0"}

	scheduler := NewScheduler(buffers, transport, dsn, func() *protocol.SdkInfo { return sdkInfo }, nil)

	transport.SetRateLimited("error", true)

	scheduler.Start()
	defer scheduler.Stop(100 * time.Millisecond)

	item := &testTelemetryItem{id: 1, data: "test"}
	buffer.Offer(item)
	scheduler.Signal()

	time.Sleep(200 * time.Millisecond)

	if transport.GetSendCount() > 0 {
		t.Errorf("Expected 0 items to be processed due to rate limiting, got %d", transport.GetSendCount())
	}

	if transport.GetRateLimitedCalls() == 0 {
		t.Error("Expected rate limit check to be called")
	}
}

func TestTelemetrySchedulerStartStop(t *testing.T) {
	transport := &testutils.MockTelemetryTransport{}
	dsn := &protocol.Dsn{}

	buffer := NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil)
	buffers := map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
		ratelimit.CategoryError: buffer,
	}
	// no log buffer used in simplified scheduler tests
	sdkInfo := &protocol.SdkInfo{Name: "test-sdk", Version: "1.0.0"}

	scheduler := NewScheduler(buffers, transport, dsn, func() *protocol.SdkInfo { return sdkInfo }, nil)

	scheduler.Start()
	scheduler.Start()

	item := &testTelemetryItem{id: 1, data: "test"}
	buffer.Offer(item)
	scheduler.Signal()

	scheduler.Stop(time.Second)
	scheduler.Stop(time.Second)

	if transport.GetSendCount() == 0 {
		t.Error("Expected at least 1 item to be processed")
	}
}

func TestTelemetrySchedulerContextCancellation(t *testing.T) {
	transport := &testutils.MockTelemetryTransport{}
	dsn := &protocol.Dsn{}

	buffer := NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryError, 10, OverflowPolicyDropOldest, 1, 0, nil)
	buffers := map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
		ratelimit.CategoryError: buffer,
	}
	sdkInfo := &protocol.SdkInfo{Name: "test-sdk", Version: "1.0.0"}

	scheduler := NewScheduler(buffers, transport, dsn, func() *protocol.SdkInfo { return sdkInfo }, nil)

	scheduler.Start()

	for i := 1; i <= 5; i++ {
		item := &testTelemetryItem{id: i, data: "test"}
		buffer.Offer(item)
	}
	scheduler.Signal()

	done := make(chan struct{})
	go func() {
		defer close(done)
		scheduler.Stop(100 * time.Millisecond)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("Scheduler stop took too long")
	}
}

func TestTelemetrySchedulerRecordsFullDiscardCountsOnEnvelopeError(t *testing.T) {
	transport := &testutils.MockTelemetryTransport{}
	dsn := &protocol.Dsn{}
	recorder := reportpkg.NewAggregator()

	buffer := NewRingBuffer[protocol.TelemetryItem](ratelimit.CategoryTransaction, 10, OverflowPolicyDropOldest, 1, 0, nil)
	buffers := map[ratelimit.Category]Buffer[protocol.TelemetryItem]{
		ratelimit.CategoryTransaction: buffer,
	}
	sdkInfo := &protocol.SdkInfo{Name: "test-sdk", Version: "1.0.0"}

	scheduler := NewScheduler(buffers, transport, dsn, func() *protocol.SdkInfo { return sdkInfo }, recorder)

	buffer.Offer(&failingTransactionTelemetryItem{
		testTelemetryItem: testTelemetryItem{data: "tx", category: ratelimit.CategoryTransaction},
		spanCount:         3,
	})

	scheduler.Flush(time.Second)

	clientReport := recorder.TakeReport()
	if clientReport == nil {
		t.Fatal("expected client report")
	}

	outcomes := map[ratelimit.Category]int64{}
	for _, discarded := range clientReport.DiscardedEvents {
		if discarded.Reason != reportpkg.ReasonInternalError {
			t.Fatalf("unexpected reason: %s", discarded.Reason)
		}
		outcomes[discarded.Category] += discarded.Quantity
	}

	if outcomes[ratelimit.CategoryTransaction] != 1 {
		t.Fatalf("expected one discarded transaction, got %d", outcomes[ratelimit.CategoryTransaction])
	}
	if outcomes[ratelimit.CategorySpan] != 3 {
		t.Fatalf("expected discarded span count to be recorded, got %d", outcomes[ratelimit.CategorySpan])
	}
}

// blockingFlushTransport parks Stop's flush until the run goroutine is between
// its cancellation check and cond.Wait.
type blockingFlushTransport struct {
	testutils.MockTelemetryTransport
	flushing chan struct{}
	release  chan struct{}
}

func (b *blockingFlushTransport) FlushWithContext(ctx context.Context) bool {
	select {
	case b.flushing <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return true
	case <-ctx.Done():
		return false
	}
}

// waitWindowCtx calls inWindow the first time Err returns nil while armed,
// which is while run holds s.mu just before cond.Wait.
type waitWindowCtx struct {
	context.Context
	armed    atomic.Bool
	once     sync.Once
	inWindow func()
}

func (c *waitWindowCtx) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	if c.armed.Load() {
		c.once.Do(c.inWindow)
	}
	return nil
}

func TestTelemetrySchedulerStopWakesRunInWaitWindow(t *testing.T) {
	transport := &blockingFlushTransport{flushing: make(chan struct{}, 1), release: make(chan struct{})}
	scheduler := NewScheduler(nil, transport, &protocol.Dsn{}, nil, nil)
	ctx := &waitWindowCtx{Context: scheduler.ctx}
	ctx.inWindow = func() {
		close(transport.release)
		// With the fix, Stop cannot cancel until run releases s.mu in
		// cond.Wait. Without it, Stop cancels here and its broadcast is lost.
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	scheduler.ctx = ctx
	scheduler.Start()

	go scheduler.Stop(5 * time.Second)
	<-transport.flushing
	ctx.armed.Store(true)
	scheduler.cond.Broadcast()

	done := make(chan struct{})
	go func() {
		defer close(done)
		scheduler.processingWg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run goroutine did not exit after Stop")
	}
}

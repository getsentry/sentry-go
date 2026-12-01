package sentry

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go/attribute"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"
)

func TestCaptureMergesScopeSnapshotAndEvent(t *testing.T) {
	global := cleanGlobalScope(t)
	global.SetTags(map[string]string{"global": "global", "shared": "global"})
	global.SetContext("shared", Context{"source": "global"})
	global.SetUser(User{ID: "global"})
	global.SetFingerprint([]string{"global"})
	global.SetLevel(LevelWarning)
	AddBreadcrumb(ContextWithScope(context.Background(), global), &Breadcrumb{Message: "global"})
	global.AddAttachment(&Attachment{Filename: "global.txt"})

	ctx, current := WithScope(context.Background())
	current.SetTags(map[string]string{"current": "current", "shared": "current"})
	current.SetContext("shared", Context{"source": "current"})
	current.SetUser(User{ID: "current"})
	current.SetFingerprint([]string{"current"})
	current.SetLevel(LevelError)
	AddBreadcrumb(ContextWithScope(context.Background(), current), &Breadcrumb{Message: "current"})
	current.AddAttachment(&Attachment{Filename: "current.txt"})

	event := &Event{
		Tags:        map[string]string{"event": "event", "shared": "event"},
		Contexts:    map[string]Context{"shared": {"source": "event"}},
		User:        User{ID: "event"},
		Fingerprint: []string{"event"},
		Level:       LevelFatal,
		Breadcrumbs: []*Breadcrumb{{Message: "event"}},
		Attachments: []*Attachment{{Filename: "event.txt"}},
	}

	client, transport := newCaptureTestClient(t, ClientOptions{MaxBreadcrumbs: defaultMaxBreadcrumbs})
	require.NotEmpty(t, CaptureEvent(ContextWithClient(ctx, client), event, WithLevel(LevelDebug)))
	captured := requireSingleEvent(t, transport)

	want := &Event{
		Tags:     map[string]string{"global": "global", "current": "current", "event": "event", "shared": "event"},
		Contexts: map[string]Context{"shared": {"source": "event"}},
		User:     User{ID: "event"}, Fingerprint: []string{"event"}, Level: LevelDebug,
		Breadcrumbs: []*Breadcrumb{{Message: "global"}, {Message: "current"}, {Message: "event"}},
		Attachments: []*Attachment{{Filename: "global.txt"}, {Filename: "current.txt"}, {Filename: "event.txt"}},
	}
	if diff := cmp.Diff(want, captured,
		cmpopts.IgnoreFields(Event{}, "EventID", "Timestamp", "Sdk", "sdkMetaData", "Platform", "Release", "ServerName"),
		cmpopts.IgnoreUnexported(Event{}), cmpopts.IgnoreFields(Breadcrumb{}, "Timestamp"),
		cmpopts.IgnoreMapEntries(func(key string, _ Context) bool { return key == traceContextKey }),
	); diff != "" {
		t.Error(diff)
	}

	t.Run("transaction", func(t *testing.T) {
		ctx, scope := WithScope(ctx)
		scope.SetContext(traceContextKey, Context{"source": "scope"})
		var seen map[string]Context
		client, transport := newCaptureTestClient(t, ClientOptions{
			BeforeSendTransaction: func(tx *Transaction, _ *EventHint) *Transaction {
				seen = tx.Contexts
				return tx
			},
		})
		client.captureTransaction(ContextWithClient(ctx, client), &Transaction{
			Tags:     map[string]string{"event": "event", "shared": "event"},
			Contexts: map[string]Context{"shared": {"source": "event"}},
		}, nil)
		want := &Transaction{
			Tags:     map[string]string{"global": "global", "current": "current", "event": "event", "shared": "event"},
			Contexts: map[string]Context{"shared": {"source": "event"}},
			User:     User{ID: "current"},
		}
		if diff := cmp.Diff(want, transport.Transactions()[0],
			cmpopts.IgnoreFields(Transaction{}, "EventID", "Sdk", "Platform", "Release", "ServerName", "Trace"),
		); diff != "" {
			t.Error(diff)
		}
		require.NotContains(t, seen, traceContextKey)
	})

	t.Run("scope DSC follows matching trace and event DSC", func(t *testing.T) {
		traceID, spanID := TraceID{0xab}, SpanID{2}
		for _, test := range []struct {
			name, source string
			matching     bool
			uppercase    bool
			nativeSpanID SpanID
			eventDSC     DynamicSamplingContext
		}{
			{name: "typed", source: "typed", matching: true},
			{name: "string", source: "string", matching: true},
			{name: "string uppercase", source: "string", matching: true, uppercase: true},
			{name: "external", source: "external", matching: true},
			{name: "external foreign", source: "external"},
			{name: "external matching native span", source: "external", matching: true, nativeSpanID: spanID},
			{name: "external different native span", source: "external", matching: true, nativeSpanID: SpanID{3}},
			{name: "event", source: "typed", matching: true, eventDSC: DynamicSamplingContext{Entries: map[string]string{"sampled": "false"}}},
			{name: "frozen empty event", source: "typed", matching: true, eventDSC: DynamicSamplingContext{Frozen: true}},
		} {
			t.Run(test.name, func(t *testing.T) {
				dscTraceID := traceID
				if !test.matching {
					dscTraceID = TraceID{3}
				}
				dsc := DynamicSamplingContext{Frozen: true, Entries: map[string]string{traceIDContextKey: dscTraceID.String(), "public_key": "public"}}
				if test.uppercase {
					dsc.Entries[traceIDContextKey] = strings.ToUpper(dsc.Entries[traceIDContextKey])
				}
				scope := NewScope()
				scope.SetPropagationContext(PropagationContext{TraceID: dscTraceID, SpanID: spanID, DynamicSamplingContext: dsc})
				client, transport := newCaptureTestClient(t, ClientOptions{})
				ctx := ContextWithClient(ContextWithScope(context.Background(), scope), client)
				event := &Event{sdkMetaData: sdkMetaData{dsc: test.eventDSC}}
				var native *Span
				if test.nativeSpanID != zeroSpanID {
					native = &Span{traceID: traceID, spanID: test.nativeSpanID, parent: &Span{}, op: "db.query", name: "read users", status: SpanStatusOK, attributes: []attribute.Builder{attribute.String("query", "users")}}
					ctx = context.WithValue(ctx, spanContextKey{}, native)
				}
				switch test.source {
				case "typed":
					event.Contexts = map[string]Context{traceContextKey: {traceIDContextKey: traceID, spanIDContextKey: spanID}}
				case "string":
					event.Contexts = map[string]Context{traceContextKey: {traceIDContextKey: traceID.String(), spanIDContextKey: spanID.String()}}
				case "external":
					client.externalTraceResolver = testExternalResolverFunc(func(context.Context) (TraceID, SpanID, Sampled, bool) { return traceID, spanID, SampledUndefined, true })
				}
				require.NotEmpty(t, CaptureEvent(ctx, event))
				captured := requireSingleEvent(t, transport)
				if native != nil {
					want := Context{traceIDContextKey: traceID.String(), spanIDContextKey: spanID.String()}
					if native.spanID == spanID {
						want["op"], want["description"], want["status"], want["data"] = "db.query", "read users", "ok", map[string]any{"query": "users"}
					}
					require.Equal(t, want, captured.Contexts[traceContextKey])
				}
				require.Equal(t, traceID.String(), fmt.Sprint(captured.Contexts[traceContextKey][traceIDContextKey]))
				switch {
				case test.eventDSC.HasEntries() || test.eventDSC.IsFrozen():
					require.Equal(t, test.eventDSC.Entries, captured.sdkMetaData.dsc.Entries)
				case test.matching:
					require.Equal(t, dsc.Entries, captured.sdkMetaData.dsc.Entries)
				default:
					require.Empty(t, captured.sdkMetaData.dsc.Entries)
				}
			})
		}
	})

	t.Run("explicit scope and event trace contexts win", func(t *testing.T) {
		for _, source := range []string{"propagation", "native", "external"} {
			t.Run(source, func(t *testing.T) {
				client, transport := newCaptureTestClient(t, ClientOptions{})
				scope := NewScope()
				custom := Context{traceIDContextKey: TraceID{1}.String(), spanIDContextKey: SpanID{1}.String(), "op": "custom"}
				scope.SetContext(traceContextKey, custom)
				ctx := ContextWithClient(ContextWithScope(context.Background(), scope), client)
				switch source {
				case "propagation":
					scope.SetPropagationContext(PropagationContext{TraceID: TraceID{2}, SpanID: SpanID{2}})
				case "native":
					ctx = context.WithValue(ctx, spanContextKey{}, &Span{traceID: TraceID{3}, spanID: SpanID{3}})
				case "external":
					client.externalTraceResolver = testExternalResolverFunc(func(context.Context) (TraceID, SpanID, Sampled, bool) {
						return TraceID{3}, SpanID{3}, SampledUndefined, true
					})
				}
				require.NotEmpty(t, CaptureMessage(ctx, "scope trace"))
				require.Equal(t, custom, requireSingleEvent(t, transport).Contexts[traceContextKey])
				explicit := Context{traceIDContextKey: TraceID{4}.String(), spanIDContextKey: SpanID{4}.String()}
				require.NotEmpty(t, CaptureEvent(ctx, &Event{Contexts: map[string]Context{traceContextKey: explicit}}))
				require.Equal(t, explicit, transport.Events()[1].Contexts[traceContextKey])
			})
		}
	})
}

func TestCaptureObservesCurrentScopeContents(t *testing.T) {
	global := cleanGlobalScope(t)
	global.SetTag("tag", "global")
	AddBreadcrumb(ContextWithScope(context.Background(), global), &Breadcrumb{Message: "global"})

	populated := func() *Scope {
		scope := NewScope()
		scope.SetTag("tag", "current")
		AddBreadcrumb(ContextWithScope(context.Background(), scope), &Breadcrumb{Message: "current"})
		return scope
	}

	for _, test := range []struct {
		name  string
		scope func() *Scope
	}{
		{"remove", func() *Scope {
			scope := populated()
			scope.RemoveTag("tag")
			scope.ClearBreadcrumbs()
			return scope
		}},
		{"clear", func() *Scope {
			scope := populated()
			scope.Clear()
			return scope
		}},
		{"empty scope", NewScope},
		{"global scope", GlobalScope},
		{"no scope", func() *Scope {
			AddBreadcrumb(context.Background(), &Breadcrumb{Message: "dropped"})
			return nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, transport := newCaptureTestClient(t, ClientOptions{MaxBreadcrumbs: defaultMaxBreadcrumbs})
			ctx := ContextWithScope(ContextWithClient(context.Background(), client), test.scope())
			require.NotEmpty(t, CaptureEvent(ctx, NewEvent()))
			captured := requireSingleEvent(t, transport)
			require.Equal(t, "global", captured.Tags["tag"])
			require.Len(t, captured.Breadcrumbs, 1)
			require.Equal(t, "global", captured.Breadcrumbs[0].Message)
		})
	}
}

func TestCaptureBreadcrumbOrderAndLimit(t *testing.T) {
	global := cleanGlobalScope(t)
	AddBreadcrumb(ContextWithScope(context.Background(), global), &Breadcrumb{Message: "global-1", Timestamp: testNow.Add(4 * time.Hour)})
	AddBreadcrumb(ContextWithScope(context.Background(), global), &Breadcrumb{Message: "global-2", Timestamp: testNow.Add(3 * time.Hour)})

	ctx, current := WithScope(context.Background())
	AddBreadcrumb(ContextWithScope(context.Background(), current), &Breadcrumb{Message: "current", Timestamp: testNow.Add(2 * time.Hour)})

	for _, test := range []struct {
		name  string
		limit int
		want  []string
	}{
		{name: "ordered", limit: 10, want: []string{"global-1", "global-2", "current", "event"}},
		{name: "trim generic first", limit: 2, want: []string{"current", "event"}},
		{name: "disabled scope breadcrumbs", limit: -1, want: []string{"event"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := &Event{Breadcrumbs: []*Breadcrumb{{Message: "event", Timestamp: testNow.Add(time.Hour)}}}
			client, transport := newCaptureTestClient(t, ClientOptions{MaxBreadcrumbs: test.limit})
			require.NotEmpty(t, CaptureEvent(ContextWithClient(ctx, client), event))
			require.Equal(t, test.want, breadcrumbMessages(requireSingleEvent(t, transport).Breadcrumbs))
		})
	}
}

func TestCaptureRunsProcessorsFromGenericToSpecific(t *testing.T) {
	global := cleanGlobalScope(t)
	var order []string
	processor := func(name string, want Level) EventProcessor {
		return func(event *Event, _ *EventHint) *Event {
			require.Equal(t, want, event.Level, name)
			order = append(order, name)
			return event
		}
	}
	global.AddEventProcessor(processor("global scope", LevelDebug))
	ctx, current := WithScope(context.Background())
	current.SetLevel(LevelError)
	current.AddEventProcessor(processor("current scope", LevelDebug))
	data := Context{"value": "scope"}
	current.SetContext("custom", data)
	current.AddEventProcessor(func(event *Event, _ *EventHint) *Event {
		event.Contexts["custom"]["value"] = "event"
		event.Level = LevelFatal
		return event
	})
	client, transport := newCaptureTestClient(t, ClientOptions{
		MaxBreadcrumbs: defaultMaxBreadcrumbs,
		BeforeSend:     processor("before send", LevelFatal),
	})
	client.AddEventProcessor(processor("client", LevelFatal))

	require.NotEmpty(t, CaptureEvent(ContextWithClient(ctx, client), NewEvent(), WithLevel(LevelDebug)))
	require.Equal(t, []string{"global scope", "current scope", "client", "before send"}, order)
	require.Equal(t, LevelFatal, requireSingleEvent(t, transport).Level)
	require.Equal(t, Context{"value": "scope"}, data)
}

func cleanGlobalScope(t testing.TB) *Scope {
	t.Helper()
	global := GlobalScope()
	original := global.Clone()
	originalLastEventID := global.lastEventIDSnapshot()
	global.mu.Lock()
	global.scopeData = newScopeData(PropagationContext{})
	global.eventProcessors = nil
	global.mu.Unlock()
	t.Cleanup(func() {
		global.mu.Lock()
		global.scopeData = original.scopeData
		global.eventProcessors = original.eventProcessors
		global.mu.Unlock()
		global.setLastEventID(originalLastEventID)
	})
	return global
}

func requireSingleEvent(t *testing.T, transport *MockTransport) *Event {
	t.Helper()
	events := transport.Events()
	require.Len(t, events, 1)
	return events[0]
}

func breadcrumbMessages(breadcrumbs []*Breadcrumb) []string {
	messages := make([]string, len(breadcrumbs))
	for i, breadcrumb := range breadcrumbs {
		messages[i] = breadcrumb.Message
	}
	return messages
}

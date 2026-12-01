# Migration Guide

## Upgrading to v1

The v1 version of the SDK introduces a new, ergonomic API built around Go's
`context.Context`. Request isolation now works by default. You pass `context.Context` and
the SDK uses it to decide which scope and which trace an event belongs to, without the need
to clone a `Hub`. Linking works through the same context, so that errors, logs and metrics
are attached to the request's trace and show up linked in Sentry.

v1 also includes transport improvements. Telemetry buffers are now always enabled, which
moves serialization to the background and sends events by priority to limit drops.

> [!NOTE]
> v1 is in alpha. Let us know how the upgrade goes in the
> [v1 alpha feedback issue](https://github.com/getsentry/sentry-go/issues/1463).

The following sections cover the changes most applications need to make.
[Appendix: All API Breakages](#appendix-all-api-breakages) maps every removed or
changed API to its v1 replacement.

### Scopes

`WithScope(ctx)` forks the scope carried by `ctx`, or starts one, and returns a
context that carries it. Middlewares do this for every request. For isolated work,
fork a scope from the context you already have and keep passing the returned context:

```go
func processJob(ctx context.Context, job Job) {
	ctx, scope := sentry.WithScope(ctx)
	scope.SetTag("job", job.Name)
	sentry.AddBreadcrumb(ctx, &sentry.Breadcrumb{Message: "job started"})
	if err := job.Run(ctx); err != nil {
		sentry.CaptureError(ctx, err)
	}
}
```

Start from `context.Background()` only when there is no context to pass down, such
as in `main`. A context without a scope still captures events, but drops
breadcrumbs and has no last event ID.

If you are new to `context.Context`, see the [`context` package documentation](https://pkg.go.dev/context)
and [Go Concurrency Patterns: Context](https://go.dev/blog/context).

### Capturing events

`CaptureError`, `CaptureMessage`, `CaptureEvent`, `CaptureCheckIn`, `AddBreadcrumb`,
and `WithMonitor` now take `context.Context` as their first argument. Hints, which
used to be required arguments or separate methods such as `CaptureEventWithHint`,
are now optional trailing options. Use `WithEventHint` and `WithLevel` for a single
capture, and `WithBreadcrumbHint` for a single breadcrumb:

```go
sentry.CaptureMessage(ctx, "Payment delayed", sentry.WithLevel(sentry.LevelWarning))
client.CaptureError(ctx, err, sentry.WithEventHint(hint))
```

### Integrations

Integrations fork a scope for every request. Get the request's context from the
integration, and use it like any other context:

```go
// net/http
func handler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sentry.ScopeFromContext(ctx).SetTag("page", "checkout")
	sentry.CaptureError(ctx, err)
}

// Gin
func handler(c *gin.Context) {
	ctx := sentrygin.GetContext(c)
	sentry.CaptureError(ctx, err)
}

// gRPC
func (s *server) GetUser(ctx context.Context, req *pb.GetUserRequest) (*pb.User, error) {
	sentry.CaptureError(ctx, err)
}
```

The appendix lists how to get the request's context for every integration.

### Tracing

Starting a span no longer changes the scope. Previously, `StartSpan` stored the span
on the hub's scope, and any later capture through that hub was linked to it, even
from another goroutine. Now an event is linked only to the span carried by the
context you pass, so pass the context `StartSpan` returns instead of the context you
started the span from:

```go
ctx, span := sentry.StartSpan(ctx, "authorize payment", sentry.WithOpName("payment.authorize"))
defer span.End()
sentry.CaptureError(ctx, err)
```

A span no longer has exported fields. Set its name, status and attributes through
methods, which are safe to call from any goroutine and do nothing on a nil span, so
the result of `SpanFromContext` needs no nil check. Attributes replace `SetData` and
`SetTag`; their values are strings, numbers, booleans, or slices of those:

```go
ctx, span := sentry.StartSpan(ctx, "SELECT users",
	sentry.WithOpName("db.query"),
	sentry.WithSpanAttributes(attribute.String("db.system.name", "postgresql")))
span.SetAttributes(attribute.Int("db.rows", 3))
span.SetStatus(sentry.SpanStatusInternalError)
span.End()
```

Once a span has ended, later writes to it are ignored.

The integrations continue incoming traces for you. Without an integration, start the
transaction with `ContinueFromRequest(r)`, or with `ContinueFromHeaders(trace, baggage)`.

A transaction is no longer an `Event`. `BeforeSendTransaction` receives a `Transaction`,
whose `Trace` field describes the root span, and event processors only run for error
events. Transactions still carry the scope's user, request, tags and contexts, so repeat
in `BeforeSendTransaction` whatever an event processor redacts:

```go
BeforeSendTransaction: func(tx *sentry.Transaction, hint *sentry.EventHint) *sentry.Transaction {
	if tx.Trace.Op == "http.server" && tx.Name == "GET /health" {
		return nil
	}
	return tx
},
```

### Logs and metrics

Pass the context to loggers and meters. The Logrus and Zerolog integrations take
a context and use its client instead of creating one, to align with the other integrations:

```go
ctx = sentry.ContextWithClient(ctx, client)

// Logrus
logger.AddHook(sentrylogrus.NewLogHook(ctx, levels))
logger.WithContext(ctx).Info("Job started")

// Zerolog
writer, err := sentryzerolog.New(ctx, writerOptions)
```

### Transports

Custom transports send envelopes and flush with a context. The new async
transport includes priority scheduling, background serialization and flushing
fixes. To create a custom transport, import `github.com/getsentry/sentry-go/protocol` and implement:

```go
type Transport interface {
	Configure(options sentry.ClientOptions)
	SendEnvelope(ctx context.Context, envelope *protocol.Envelope) error
	Flush(ctx context.Context) bool
	Close()
}
```

### Appendix: All API Breakages

<details>
<summary>Scopes and hubs</summary>

| Before | v1 |
| --- | --- |
| `CurrentHub().Scope()` or global `ConfigureScope(...)` | `GlobalScope()` for application-wide data |
| `GetHubFromContext(ctx).Scope()` | `ScopeFromContext(ctx)` |
| `HasHubOnContext(ctx)` | `ScopeFromContext(ctx) != nil` |
| `hub.Clone()` or callback-based `WithScope(...)` | `ctx, scope := sentry.WithScope(ctx)` |
| `PushScope()` and `PopScope()` | `WithScope(ctx)` for the temporary work, then keep using `ctx` |
| `NewHub(client, scope)` and `SetHubOnContext(ctx, hub)` | `ContextWithScope(ctx, scope)` and `ContextWithClient(ctx, client)` |
| `hub.Client()` | `ClientFromContext(ctx)` |
| `hub.BindClient(client)` | `ctx = sentry.ContextWithClient(ctx, client)` |
| `LastEventID()` or `hub.LastEventID()` | `LastEventID(ctx)` |
| `hub.Flush(timeout)` or `hub.FlushWithContext(ctx)` | `ClientFromContext(ctx).Flush(ctx)` |
| `Flush(timeout)` and `FlushWithContext(ctx)`, on the package and on `Client` | `Flush(ctx)`; set the timeout with `context.WithTimeout` |
| `scope.AddBreadcrumb(breadcrumb, limit)` | `sentry.AddBreadcrumb(ctx, breadcrumb)`, which applies `BeforeBreadcrumb` and `MaxBreadcrumbs` of the context's client |

</details>

<details>
<summary>Capturing</summary>

| Before | v1 |
| --- | --- |
| `CaptureMessage`, `CaptureEvent`, `CaptureCheckIn`, `AddBreadcrumb` | The same functions with `ctx` as the first argument |
| `CaptureException(err)` | `CaptureError(ctx, err)`; `CaptureException(ctx, err)` still works and is deprecated |
| Hub capture methods, such as `hub.CaptureException(err)` | The package-level functions with `ctx` |
| `hub.CaptureEventWithHint(event, hint)` | `CaptureEvent(ctx, event, sentry.WithEventHint(hint))` |
| `client.CaptureException(err, hint, scope)` and the other client capture methods | `client.CaptureError(ctx, err, sentry.WithEventHint(hint))`, with `ContextWithScope(ctx, scope)` |
| Breadcrumb hint argument | `AddBreadcrumb(ctx, breadcrumb, sentry.WithBreadcrumbHint(hint))` |
| `WithMonitor(slug, config, fn)` and `hub.WithMonitor` | `WithMonitor(ctx, slug, config, fn)`, where `fn` is `func(ctx context.Context) error` and receives the job's scope; `sentrycron.AddFunc` takes the same callback |
| `Recover()` and `RecoverWithContext(ctx)` | `defer sentry.Recover(ctx, nil)` |
| `EventModifier`, `client.EventFromMessage`, `EventFromException`, `EventFromCheckIn` | Capture methods, scope setters, and `BeforeSend` or event processors |
| `Event.CheckIn` and `Event.MonitorConfig` | Removed; a check-in is no longer an event. Event processors don't receive check-ins and scope attachments aren't sent with them |
| `Event.MarshalJSON` and `Span.MarshalJSON` | Removed; `json.Marshal` encodes an event by its field tags. A span has no exported fields to encode |
| `ToEnvelope`, `ToEnvelopeItem`, `GetCategory`, `GetEventID`, `GetSdkInfo`, `GetDynamicSamplingContext`, `MakeSerializationSafe`, and `DiscardCounts` on `Event` | Removed; they were SDK internals |
| Reading `Event.Modules` in `BeforeSend` or an event processor | Modules are added after the callbacks run; set `Event.Modules` to send your own |
| Reading scope attachments from `Event.Attachments` in `BeforeSend` or an event processor | Scope attachments are added after the callbacks run. `Scope.AddAttachment` copies the attachment, so changing it afterwards has no effect |
| `AddGlobalEventProcessor(processor)` | `GlobalScope().AddEventProcessor(processor)` |
| `EventHint.EventID` | Removed. The SDK never read it, so setting it had no effect; set `Event.EventID` to choose an ID |
| `EventHint.Response` | Removed. The SDK never set it |
| `Event.Transaction` and the `transaction` field of `sentryzerolog` | Removed. The SDK never set it on error events; the zerolog field is sent as a tag |
| `Stacktrace.FramesOmitted`, `MetricTypeInvalid`, `sentryzerolog.FieldRequest`, `protocol.NewTransactionItem` | Removed; the SDK never used them |
| `TraceContext.Map()`, `PropagationContext.Map()` | Removed; they were SDK internals |
| JSON encoding of `CheckIn` | Removed. `CheckIn` is the input of `CaptureCheckIn`, not the payload |
| `NewFrame`, `ExtractStacktrace`, `Mechanism.SetUnhandled`, `Scope.ApplyToEvent`, `SDKMetaData` | Removed. They were steps of the SDK's own capture path that nothing outside the package called. Use `NewStacktrace()`, `Event.SetException`, and the `Mechanism.Handled` field |
| `*BreadcrumbHint` in `BeforeBreadcrumb` | `BreadcrumbHint` by value, as it is already a map |
| A `func(*Span)` passed as a `SpanOption` | `SpanOption` is sealed; use the `With...` and `ContinueFrom...` constructors, and the span's setters after `StartSpan` |
| `hint.Context.Value(sentry.RequestContextKey)` in `BeforeSend` or `BeforeSendTransaction` | `hint.Request`, set on every capture whose scope has a request. For FastHTTP and Fiber it is the converted `*http.Request` |
| `Capture*` and `Recover` returning `*EventID` | They return `EventID`; it is empty when nothing was captured |
| `EventHint.OriginalException` and `EventHint.RecoveredException` | `EventHint.OriginalError` and `EventHint.RecoveredPanic`, to match `CaptureError`. A struct field cannot be aliased, so there are no deprecated names |

</details>

<details>
<summary>Integrations</summary>

`GetHubFromContext`, `SetHubOnContext`, and `GetSpanFromContext` are replaced by
`GetContext`, which returns the request's context.

| Integration | Request context |
| --- | --- |
| net/http, Negroni | `r.Context()` |
| gRPC | The handler's `ctx` argument |
| Gin | `sentrygin.GetContext(c)` |
| Echo | `sentryecho.GetContext(c)` |
| Fiber and Fiber v3 | `sentryfiber.GetContext(c)` from the matching integration module |
| FastHTTP | `sentryfasthttp.GetContext(c)` |
| Iris | `sentryiris.GetContext(c)` |

</details>

<details>
<summary>Tracing</summary>

| Before | v1 |
| --- | --- |
| `StartSpan(ctx, op, opts...) *Span` | `ctx, span := StartSpan(ctx, name, WithOpName(op))`. The name is the transaction name of a root span and the description of a child, and the returned context carries the span |
| `StartTransaction(ctx, name, opts...)` | `StartSpan(ctx, name, opts...)`. `StartTransaction` returned the transaction already in `ctx` and ignored the options, so finishing it sent the integration's transaction early; `StartSpan` starts a child instead |
| `span.SetDynamicSamplingContext(dsc)` | Removed; `ContinueFromHeaders` and `ContinueFromRequest` set it from the incoming trace |
| `span.StartChild(op, opts...)` | `StartSpan(span.Context(), name, WithOpName(op))`; it duplicated `StartSpan` |
| `WithTransactionName(name)` and `WithDescription(description)` | Pass the name to `StartSpan`; they duplicated its name argument |
| `scope.GetSpan()` or an integration's `GetSpanFromContext(c)` | `SpanFromContext(ctx)`, or `TransactionFromContext(ctx)` for the root |
| `scope.SetSpan(span)` | Pass `span.Context()` to subsequent calls |
| `ContinueTrace(hub, trace, baggage)` | `ContinueFromHeaders(trace, baggage)` |
| `ContinueFromTrace(trace)` | `ContinueFromHeaders(trace, "")` |
| `hub.GetTraceparent()` | `GetTraceparent(ctx)` |
| `hub.GetTraceparentW3C()` | `GetTraceparentW3C(ctx)` |
| `hub.GetBaggage()` | `GetBaggage(ctx)` |
| `BeforeSendTransaction func(*Event, *EventHint) *Event` | `BeforeSendTransaction func(*Transaction, *EventHint) *Transaction` |
| `Event.Type`, `Event.StartTime`, `Event.Spans`, and `Event.TransactionInfo` | Removed; use `Transaction`, whose root span is `Transaction.Trace` instead of `Contexts["trace"]` |
| `[]*Span` child spans in `BeforeSendTransaction` | `Transaction.Spans` is `[]*TransactionSpan`: plain copies of the payload fields, without the `Span` methods; `Data` can be nil |
| `CaptureEvent` with a transaction event | Removed; finish a root span to send a transaction |
| Event processors receiving transactions | Event processors only receive error events; use `BeforeSendTransaction` |
| `IgnoreTransactions` matching error events by `Event.Transaction` | `IgnoreTransactions` only drops transactions |
| Level, fingerprint, modules, breadcrumbs, and scope attachments on transactions | No longer sent |
| `TracesSampler.Sample(ctx)` | Call the sampler. |
| `SamplingContext.Parent` | Use `ParentSampled` and `ParentSampleRate` for the upstream decision |
| `SamplingContext.Span` | `SamplingContext.Name`, `Attributes` (the operation is `Attributes["sentry.op"]`) and `Context`, the context the root span is started with |
| `span.TraceID`, `span.SpanID` | `span.TraceID()`, `span.SpanID()` |
| `span.Name = name`, or `span.Description = name` on a child | `span.SetName(name)` |
| `span.Status = status` | `span.SetStatus(status)` |
| `span.SetData(key, value)`, `span.Data[key] = value` | `span.SetAttributes(attribute.String(key, value))`, or the constructor for the value's type. Nested values are not supported; an integer reaches `BeforeSendTransaction` as an `int` |
| `span.SetTag(key, value)`, `span.Tags` | `span.SetAttributes(attribute.String(key, value))`. Spans are sent without tags, and `TransactionSpan` has no `Tags`. Use `scope.SetTag` for the tags of a transaction |
| `span.SetContext(key, value)` | `scope.SetContext(key, value)` |
| `span.Op`, `span.Origin`, `span.Source` | `WithOpName`, `WithSpanOrigin` and `WithTransactionSource` when starting the span. Later, set the attribute `sentry.op`, `sentry.origin` or `sentry.segment.name.source` |
| `span.StartTime = t` | `StartSpan(ctx, name, WithStartTime(t))` |
| `span.EndTime = t` before `span.Finish()` | `span.End(WithEndTime(t))` |
| `span.Finish()` | `span.End()`; `Finish` is deprecated |
| `span.Sampled = sampled` | `WithSpanSampled(sampled)` when starting the span |
| Reading other fields of a span | Removed. `BeforeSendTransaction` receives them on the `Transaction` and its `Spans` |
| A description on a root span, apart from its name | Removed; a span has one name |
| Writing to a span after it finished | Ignored |
| `DynamicSamplingContextFromTransaction`, `DynamicSamplingContextFromScope` | Removed. Read the propagated values with `span.ToBaggage()` or `GetBaggage(ctx)` |
| `MergeBaggage` | Removed; it was an SDK internal |
| A trace continued from `sentry-trace` without `baggage` propagated no baggage and sent no `trace` envelope header | The SDK builds the sampling context of that trace itself, as it does for a trace it starts |
| A child span inherited the origin of its parent | A span is `manual` unless it is started with `WithSpanOrigin`; `sentryhttpclient` spans are `auto.http.stdlib.client` |
| A span or transaction without a status was sent without one | It is sent with the status `ok` |

</details>

<details>
<summary>Logs and metrics</summary>

| Before | v1 |
| --- | --- |
| `sentry.WithScopeOverride(scope)` meter option | `meter.WithCtx(sentry.ContextWithScope(ctx, scope))` |
| `sentrylogrus.NewLogHook(levels, clientOptions)` | `sentry.Init` or `sentry.NewClient`, then `NewLogHook(ctx, levels)` |
| `sentrylogrus.NewLogHookFromClient(levels, client)` | `NewLogHook(sentry.ContextWithClient(ctx, client), levels)` |
| `Hook.SetHubProvider` | `logger.WithContext(ctx)` for each entry |
| `Hook.SetFallback` and `FallbackFunc` | Removed; logs are sent asynchronously |
| `sentryzerolog.New(Config{...})` and `NewWithHub(hub, opts)` | `sentryzerolog.New(ctx, opts)` |
| `sentryzerolog.Config.ClientOptions` | `sentry.Init` or `sentry.NewClient` |
| `Event.Logs` and `Event.Metrics` | Removed; logs and metrics are no longer events |
| `GetCategory` and `MakeSerializationSafe` on `Log` and `Metric` | Removed; they were SDK internals |
| `Logger.Fatal()` exiting the process, `Logger.Panic()`, `Logger.LFatal()` | `Fatal()` only sets the level; `Panic` and `LFatal` are removed. Call `os.Exit` or `panic` yourself after `sentry.Flush` |
| `Hook.Flush(timeout)` and `Hook.FlushWithContext(ctx)` in `sentrylogrus` | `Hook.Flush(ctx)` |

</details>

<details>
<summary>Options</summary>

| Before | v1 |
| --- | --- |
| `DataCollection{UserInfo: sentry.Set(false)}` | `DataCollection{UserInfo: new(false)}`; `Option` and `Set` are removed |
| `ClientOptions.SendDefaultPII: true` | `DataCollection: &sentry.DataCollection{}`; leaving `DataCollection` unset collects no user-identifying data |
| `ClientOptions.HTTPTransport`, `HTTPProxy`, `HTTPSProxy`, and `CaCerts` | Removed; set `ClientOptions.HTTPClient`. The default client still reads `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` |
| `EnableTracing: true, TracesSampleRate: 0.5` | `TracesSampleRate: new(0.5)`. Setting `TracesSampleRate` or `TracesSampler` enables tracing, so a rate no longer does nothing without a second flag |
| `SampleRate: 0.5` | `SampleRate: new(0.5)`. Unset still sends every event, and `new(0.0)` now drops them all instead of being treated as 1.0 |

</details>

<details>
<summary>Transports</summary>

| Before | v1 |
| --- | --- |
| `Transport.SendEvent(*sentry.Event)` / built-in `SendEventWithContext` | `Transport.SendEnvelope(context.Context, *protocol.Envelope) error` |
| `Transport.Flush(timeout)` and `Transport.FlushWithContext(ctx)` | `Transport.Flush(ctx)` |
| `HTTPTransport.BufferSize` counts events | `HTTPTransport.BufferSize` counts envelopes |
| `ClientOptions.DisableTelemetryBuffer` | Removed; telemetry is always buffered, including with custom transports |
| `NoopTransport`, `NewNoopTransport`, and the `Client.Transport` field | Removed. The transport of a client cannot be replaced after creation, so the field was read-only in practice; use `NewNoopClient()` to disable sending |
| `MockTransport` and `MockLogEntry` | Removed; they were helpers for the SDK's own tests. To assert on telemetry, implement `Transport` and record the envelopes passed to `SendEnvelope`. Delivery is buffered, so call `sentry.Flush(ctx)` before asserting |
| `sentry.Dsn`, `sentry.NewDsn`, `sentry.DsnParseError` | `protocol.Dsn`, `protocol.NewDsn`, `protocol.DsnParseError`. Custom transports already import `protocol` for `Envelope`, so the root copies were a second name for the same type. `dsn.RequestHeaders()` becomes `dsn.RequestHeaders(sentry.SDKVersion)` |

</details>

### Feedback

We would love to hear your experience while trying out the SDK. You can leave your feedback under [v1 alpha](https://github.com/getsentry/sentry-go/issues/1463).

## Migrating from raven-go

A [`raven-go` to `sentry-go` migration guide](https://docs.sentry.io/platforms/go/migration/) is available at the official Sentry documentation site.

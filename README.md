# Vinculum Bus

"The [vinculum is the] processing device at the core of every Borg vessel.
It interconnects the minds of all the drones."
   -- Seven of Nine (In Voyager episode "Infinite Regress")

vinculum-bus is the core event bus functionality of Vinculum.  It's a
high-performance, feature-rich in-process EventBus for Go with
MQTT-style topic patterns and optional observability. It does not
depend on any other Vinculum projects.

## ✨ Features

### 🚀 **Core EventBus**
- **MQTT-style topics** with wildcards (`+` single-level, `#` multi-level)
- **Parameter extraction** from topic patterns (`users/+userId/events`)
- **Async & sync publishing** with error handling
- **Thread-safe** with minimal locking design
- **Graceful shutdown** and lifecycle management

### 📊 **Observability** 
- **Optional OpenTelemetry integration** (metrics + tracing)
- **Standalone metrics provider** (publishes to `$metrics` topic)
- **Minimal overhead** when observability disabled
- **Comprehensive instrumentation** (counters, histograms, gauges)
- **Interface-based** design for custom providers

### 🔧 **Developer Experience**
- **Simple API** with intuitive interfaces
- **Structured logging** with zap integration
- **Comprehensive test suite** with 83%+ coverage
- **Type-safe** subscriber patterns
- **Mock-friendly** for testing

### ⚡ **Performance**
- **Configurable buffering** (1000 messages default) for burst handling
- **Atomic operations** for counters
- **Lazy metric creation** for efficiency
- **Context propagation** for distributed tracing
- **Minimal allocations** in hot paths

## 🚀 Quick Start

```go
package main

import (
    "context"
    "github.com/tsarna/vinculum-bus"
    "github.com/tsarna/vinculum-bus/subutils"
    "go.uber.org/zap"
)

func main() {
    logger, _ := zap.NewProduction()
    ctx := context.Background()
    
    // Create and start EventBus using builder pattern
    eventBus, err := bus.NewEventBus().
        WithLogger(logger).
        Build()
    if err != nil {
        log.Fatal(err)
    }
    eventBus.Start()
    defer eventBus.Stop()
    
    // Create subscriber (nil = standalone logging subscriber)
    subscriber := subutils.NewNamedLoggingSubscriber(nil, logger, zap.InfoLevel, "MyService")
    
    // Subscribe to topic pattern (context propagation enabled)
    eventBus.Subscribe(ctx, subscriber, "users/+userId/events")
    
    // Publish messages with context
    eventBus.Publish(ctx, "users/123/events", "User logged in")
    eventBus.PublishSync(ctx, "users/456/events", "User created account")
}
```

## 📚 API Reference

### EventBus Interface

```go
type EventBus interface {
    Start() error
    Stop() error
    
    Subscribe(ctx context.Context, topic string, subscriber Subscriber) error
    Unsubscribe(ctx context.Context, topic string, subscriber Subscriber) error
    UnsubscribeAll(ctx context.Context, subscriber Subscriber) error
    
    Publish(ctx context.Context, topic string, payload any) error      // Async, fire-and-forget
    PublishSync(ctx context.Context, topic string, payload any) error  // Sync, waits for completion
}
```

### Subscriber Interface

```go
type Subscriber interface {
    OnSubscribe(ctx context.Context, topic string) error
    OnUnsubscribe(ctx context.Context, topic string) error
    OnEvent(ctx context.Context, topic string, message any, fields map[string]string) error
}
```

### Settling an Inbound Delivery

Acknowledgement is a property of the inbound delivery, not of the payload and
not of the subscriber that handles it. It cannot travel in `fields` — those are
rewritten per subscription with that subscription's own topic captures — so it
travels on the context, which crosses every hop and which the async queue
preserves (`context.WithoutCancel` drops cancellation and keeps values).

A receiver that consumes from an acknowledging broker implements `SettleOps`
for each delivery, wraps it, and puts it on the context it delivers with:

```go
ctx = bus.WithSettler(ctx, bus.NewSettler(myDeliveryOps))
err := subscriber.OnEvent(ctx, topic, payload, fields)
```

Anything downstream — across transforms, async queues, and bus hops — settles it
without knowing which protocol produced it:

```go
if s := bus.SettlerFromContext(ctx); s != nil {
    settled, err := s.Ack(ctx)   // settled reports whether this call was the one
}
```

`NewSettler` supplies the two rules that are easy to get subtly wrong per
protocol: a delivery settles **exactly once** — first `Ack` or `Nack` wins,
every later call is a no-op reporting `false` — and a settle against a token
that has gone stale (`SettleOps.Valid`) reaches the broker not at all,
returning a `*StaleError` explaining why. An acknowledgement means "someone took
responsibility", not "everyone finished".

The bus itself never settles anything and never inspects a `Settler`. Settling
is the receiver's contract with its broker; what lives here is only the
vocabulary its consumers need in common.

### Draining a Receiver

Stopping a receiver is two steps. First it stops being sent work and finishes
what it already has, bounded by a deadline — the work is user-supplied, and a
stuck expression must never be able to stop a process exiting. Then, once the
pipeline behind it has emptied, it gives up the resources the acknowledgements
were travelling over.

`DrainGate` is that lifecycle. Everything about it is the same for every
protocol except how reading stops, so that is the one thing it takes as a hook:

```go
g := bus.NewDrainGate(`mqtt receiver "sensors"`)   // the name prefixes every error

// Ask before registering, so a refusal the gate can already see costs no
// broker traffic — and undo the registration if it refuses anyway: Start and
// the refusal are one critical section, so a drain cannot land between them,
// but it can land during the registration.
if err := g.StartRefusal(); err != nil {
    return err
}
cycle, err := g.Start(lifeCtx, 1, func(readCtx, workCtx context.Context) {
    for {
        select {
        case <-readCtx.Done():
            return                       // told to stop reading
        case d, ok := <-deliveries:
            if !ok {
                return                   // the broker stopped sending
            }
            handle(workCtx, d)           // every delivery and settle rides on work
        }
    }
})
```

`readCtx` is derived from `workCtx`, so cancelling work ends reading too — and
delivering on `readCtx` instead would mean the thing that stops reading also
cancels the acknowledgement the work was about to produce.

The shutdown is a drain and then a stop:

```go
// nil: the reads block on readCtx, so cancelling it is the whole mechanism.
if err := g.Drain(ctx, nil); err != nil {
    logger.Warn("did not drain cleanly", zap.Error(err))
}
// Waits for the readers — unless a drain already gave up on them.
if err := g.Stop(nil); err != nil {
    logger.Warn("stopped with work in flight", zap.Error(err))
}
```

A receiver that has to ask its broker to stop sending passes a hook instead, and
says whether it managed it; the gate cancels as the backstop when it did not.
`Stop` takes the mirror hook, for a last act on the cycle — retiring the settle
tokens it handed out, committing what it still can — run once, on the goroutine
that owned the cycle, before any other `Stop` is released.

`Stop` ends whichever cycle is installed when it runs, which is what a client
shutting down means. A caller undoing *its own* work means something narrower,
and says so with the `CycleID` its `Start` returned:

```go
// A connect rolling back, or a recovery whose connection was replaced under
// it. Ends the cycle this caller installed, and leaves a newer one alone.
if err := g.StopCycle(cycle, retire); err != nil {
    logger.Warn("stopped with work in flight", zap.Error(err))
}
```

In a client where several paths start receivers — a connect, a channel recovery,
a reconnect, each on its own goroutine — `Stop` is how one path comes to end a
cycle another has just installed. The receiver is then registered with its broker
and reading nothing, and because the channel is healthy, nothing restarts it: the
queue is silently not consumed.

Draining is terminal: `Start` afterwards returns `ErrDrained`, because a
client's reconnect and recovery paths both end in `Start`, and anything short of
a permanent refusal leaves a window in which one of them goes back to consuming
during the phase that waits for it to have stopped. A `Start` that arrives while
a `Stop` is still finishing with the previous cycle gets `ErrStopping` instead,
which is transient. The caller that sees it is not the one that has to wait it
out — the `Stop` belongs to the recovery goroutine, not the reconnect — so the
way to wait is `AwaitStopped(ctx)` and retry. Not `Stop` and retry: a `Stop` does
wait for the owner, but a `Stop` is not a wait, and if the refusal clears first
it ends whatever cycle is current by then.

`StartRefusal()` is how to ask in advance, and it returns the error rather than a
bool because that distinction is the point: a caller that collapses `ErrStopping`
into `ErrAlreadyStarted` either waits out a condition that will not clear, or
stops a receiver another goroutine is still using. It is advisory, like
`Drained()` — a drain can land immediately after the answer — so it is worth
asking before an expensive registration, never instead of reading `Start`'s
error.

Never call a gate from inside its own `loop` or its own `retire`. `Drain` and
`Stop` wait for the readers to return, so a reader that stops its own receiver
waits for itself, and a `retire` that stops again waits for the `Stop` it is part
of. A loop whose broker has hung up returns; the stopping belongs to whoever owns
the gate.

`Track` is `NewSettler` plus the count a shutdown waits on:

```go
settler, abandon := g.Track(myDeliveryOps, bus.AutoSettle())
ctx = bus.WithSettler(ctx, settler)
...
if bus.DispositionOf(subscriber) == bus.Observed {
    abandon()   // nothing will settle this one, so release it by hand
}

g.Unsettled()   // settles that are still coming, which is what teardown waits for
```

The count comes down by itself after `Ack` and after `Nack` — whether or not
they reached the broker, since waiting longer for a broker that is refusing
acknowledgements does not produce one — and on a `Valid` that answers false,
which is where a delivery stops being this receiver's to settle. `abandon` is
only for the paths that reach no settle at all, and is never deferred.

### Creating EventBus

#### Builder Pattern

```go
// Basic EventBus
eventBus, err := bus.NewEventBus().
    WithLogger(logger).
    Build()
if err != nil {
    return err
}

// With custom buffer size
eventBus, err := bus.NewEventBus().
    WithLogger(logger).
    WithBufferSize(2000).
    Build()
if err != nil {
    return err
}

// With observability
eventBus, err := bus.NewEventBus().
    WithLogger(logger).
    WithMeterProvider(meterProvider).
    WithTracerProvider(tracerProvider).
    WithServiceInfo("my-service", "v1.0.0").
    WithBufferSize(1500).
    Build()
if err != nil {
    return err
}

// Without logger (uses nop logger)
eventBus, err := bus.NewEventBus().
    WithBufferSize(1000).
    Build()
if err != nil {
    return err
}
```

## 🎯 Topic Patterns

### Wildcards
- **`+`** - Single-level wildcard (`sensors/+/temperature`)
- **`#`** - Multi-level wildcard (`logs/#`)

### Parameter Extraction
```go
// Subscribe to pattern
eventBus.Subscribe(ctx, subscriber, "users/+userId/orders/+orderId")

// Publish message
eventBus.Publish(ctx, "users/123/orders/456", orderData)

// Subscriber receives:
// topic = "users/123/orders/456"
// fields = {"userId": "123", "orderId": "456"}
```

### Reserved `$`-prefixed topics

Topics beginning with `$` are reserved for server/system use (e.g. `$metrics`
for the standalone metrics provider). Following MQTT 5.0 §4.7.2, a topic
filter starting with a wildcard character (`+` or `#`) will **not** match a
topic beginning with `$`. To receive these topics, subscribe either exactly
(`"$metrics"`) or with a pattern whose first segment is `$`-prefixed
(`"$sys/#"`).

Topic pattern matching across the bus and its bridges is consolidated in the
`topicmatch` sub-package, which wraps `mqttpattern` and enforces this rule.
Direct callers outside the bus should prefer `topicmatch` over `mqttpattern`.

## 📊 Observability

### OpenTelemetry Metrics

The EventBus accepts a standard OTel `metric.MeterProvider`. Metrics follow
OTel semantic conventions (`messaging.client.*` where applicable).

```go
eventBus, err := bus.NewEventBus().
    WithLogger(logger).
    WithMeterProvider(meterProvider).
    WithServiceInfo("my-service", "v1.0.0").
    Build()
```

### Standalone Metrics (publish to bus)

```go
import "github.com/tsarna/vinculum-bus/o11y"

// Creates an sdkmetric.MeterProvider that periodically exports metrics to a bus topic
mp, exporter := o11y.NewStandaloneMeterProvider(eventBus, &o11y.StandaloneMetricsConfig{
    Interval:     30 * time.Second,  // Publish every 30s
    MetricsTopic: "$metrics",        // Topic for metrics
    ServiceName:  "my-service",
})
defer mp.Shutdown(ctx)

// Use the MeterProvider with the EventBus
observableEventBus, _ := bus.NewEventBus().
    WithMeterProvider(mp).
    Build()

// Subscribe to metrics snapshots
eventBus.Subscribe(ctx, metricsCollector, "$metrics")
```

#### Metrics Snapshot Format
```json
{
  "timestamp": "2025-08-28T23:02:30.773505-04:00",
  "service_name": "my-service",
  "counters": {
    "messaging.client.sent.messages": 175,
    "eventbus.subscriptions": 12,
    "messaging.client.errors": 0
  },
  "histograms": {
    "messaging.client.operation.duration": {
      "count": 25,
      "sum": 0.045,
      "bounds": [0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10],
      "bucket_counts": [10, 8, 5, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0]
    }
  },
  "gauges": {
    "eventbus.active_subscribers": 8
  }
}
```

## 🧪 Testing

### Built-in Test Utilities

```go
// Mock subscriber for testing
mockSub := &bus.MockSubscriber{}
eventBus.Subscribe(ctx, mockSub, "test/+param")

eventBus.Publish(ctx, "test/value", "message")

// Verify events
events := mockSub.GetEvents()
assert.Equal(t, 1, len(events))
assert.Equal(t, "test/value", events[0].Topic)
assert.Equal(t, "value", events[0].Fields["param"])
```

### Logging Subscriber for Debugging

```go
// Logs all events with structured data (standalone mode)
debugSub := subutils.NewNamedLoggingSubscriber(nil, logger, zap.DebugLevel, "Debug")
eventBus.Subscribe(ctx, debugSub, "#") // Subscribe to everything

// Or wrap another subscriber to add logging
// wrappedSub := subutils.NewNamedLoggingSubscriber(mySubscriber, logger, zap.DebugLevel, "Debug")
```

## 🏗️ Architecture

### Design Principles
- **Interface-based** - Easy to mock and extend
- **Dependency inversion** - Core doesn't depend on observability
- **Zero-cost abstractions** - No overhead when features not used
- **Thread-safe** - Safe for concurrent use
- **Graceful degradation** - Continues working on errors

### Performance Characteristics

Note that this README was written almost entirely by Claude and it makes bold claims, but it did actually test the performance and got the claimed numbers on a 2021 M1 Max MacBook.

- **~110ns** per publish operation (no observability, 0 allocations)
- **~529ns** per publish operation (with OpenTelemetry observability, 12 allocations)  
- **~180ns** per publish operation (with standalone metrics, 1 allocation)
- **~706ns** per PublishSync operation (waits for completion, 3 allocations)
- **4.6+ million messages/second** throughput capability
- **Zero allocations** in async publish hot path (no observability)
- **Optimized hot path** with minimal overhead
- **Configurable buffering** (default: 1000 messages) with message dropping for backpressure

## ⚙️ Configuration

### Buffer Size Configuration

Control the internal channel buffer size to handle burst traffic:

```go
// Custom buffer size for high-throughput scenarios
eventBus, err := bus.NewEventBus().
    WithLogger(logger).
    WithBufferSize(5000). // Default is 1000
    Build()
if err != nil {
    return err
}
```

**Buffer Size Guidelines:**
- **Default (1000)**: Good for most applications (~0.2ms burst capacity)
- **Small (100-500)**: Memory-constrained environments
- **Large (2000+)**: High-throughput, burst-heavy workloads
- **Very Large (10000+)**: Extreme burst scenarios (consider batching instead)

## 📖 Examples

### Basic Pub/Sub
```go
subscriber := &MySubscriber{}
eventBus.Subscribe(ctx, subscriber, "notifications/+type")
eventBus.Publish(ctx, "notifications/email", emailData)
```

### Error Handling
```go
err := eventBus.PublishSync(ctx, "critical/operation", data)
if err != nil {
    log.Error("Critical operation failed", zap.Error(err))
}
```

### Graceful Shutdown
```go
// Start EventBus
eventBus.Start()

// Handle shutdown signal
c := make(chan os.Signal, 1)
signal.Notify(c, os.Interrupt, syscall.SIGTERM)
<-c

// Graceful shutdown
eventBus.Stop() // Waits for in-flight messages
```

## 🎯 Use Cases

- **Microservice communication** within a process
- **Event-driven architectures** 
- **Decoupled component communication**
- **Real-time data processing pipelines**
- **Plugin systems** with event coordination
- **Application telemetry** and monitoring

## 🔗 Dependencies

### Core (Required)
- `go.uber.org/zap` - Structured logging
- `github.com/amir-yaghoubi/mqttpattern` - Topic pattern matching (wrapped by the `topicmatch` sub-package to enforce MQTT `$`-topic rules)

### Observability (Optional)
- `github.com/tsarna/vinculum-bus/o11y` - Observability interfaces and standalone metrics
- `github.com/tsarna/vinculum-bus/otel` - OpenTelemetry integration
- `go.opentelemetry.io/otel` - OpenTelemetry SDK (when using otel package)

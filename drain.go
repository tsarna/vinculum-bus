package bus

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// A receiver — the thing that reads deliveries from a broker and publishes them
// to a bus — stops in two steps, not one. First it stops being sent new work and
// finishes what it already has, bounded by a deadline, because the work is
// user-supplied and a stuck expression must never be able to stop a process
// exiting. Then, once the pipeline behind it has emptied, it gives up the
// resources the acknowledgements were travelling over.
//
// Everything about those two steps is the same for every protocol except one
// thing: how reading stops. Cancelling the context the reads block on is enough
// for most; AMQP has to withdraw its consumer instead, because a delivery tag
// means nothing except on the channel that issued it, so a receiver that closed
// its channel to stop consuming would invalidate every outstanding
// acknowledgement in the act of stopping.
//
// DrainGate is that lifecycle, with the divergence as a hook. It lives here
// rather than once per receiver because the rules below each cost a review round
// to find, were then transmitted from receiver to receiver as prose, and do not
// reach a receiver written by someone who has never read these repositories —
// which a plugin-registered one is, by construction.

// ErrDrained marks a Start refused because the gate has been drained. It is a
// refusal rather than a failure: the receiver stopped consuming on purpose, and
// the caller has nothing to retry.
var ErrDrained = errors.New("drained, not restarting")

// ErrAlreadyStarted marks a Start refused because a read cycle is already
// installed. A second Start without an intervening Stop is a bug in the caller.
var ErrAlreadyStarted = errors.New("already started")

// ErrStopping marks a Start refused because a Stop is still finishing with the
// previous cycle. Unlike the other two refusals it is transient, and the caller
// that sees it is not the one that has to wait it out — a client's reconnect and
// its recovery run on separate goroutines, and the Stop belongs to the other
// one.
//
// To wait for it, call AwaitStopped and retry.
//
// **Not Stop-then-retry.** A Stop that finds the cycle already taken does wait
// for the owner, which is what makes it look like a wait. It is not one: the
// Stop the caller was refused by can finish in the meantime, and the Stop then
// takes whatever cycle is current — which is some other path's, freshly
// installed, on a connection the caller knows nothing about. See StopCycle.
//
// It exists because a Stop gives up the cycle before it waits for the readers,
// so that a stuck delivery cannot keep a second Stop waiting indefinitely. A
// Start in that window would otherwise find nothing installed and install a
// second cycle over a live one, leaving two readers consuming at once — and
// leaving the next drain to answer for whichever of them it happened to take.
var ErrStopping = errors.New("stopping, not restarting yet")

// ErrStillDelivering marks a drain or a stop that left a delivery running. The
// delivery was given its bounded chance by a drain and did not take it, so
// whatever was waiting for it stopped waiting; the work may yet finish, and the
// settle it would have produced may yet arrive.
var ErrStillDelivering = errors.New("still delivering")

// StopReader asks a receiver's broker to stop sending, and reports whether
// reading was stopped **at the source**.
//
// False means it was not, and the gate ends the read loop by cancelling its
// context instead. That stops the loop either way, so the difference is in what
// happens to the deliveries the broker had already sent: withdrawn at the source
// they are handled, and abandoned they are redelivered.
//
// It is also why a drain that fell back cannot earn a clean answer from its
// deadline: the cancel is what ended the loop, so the loop finishing says
// nothing about the consumer the broker may still have registered. Within its
// bound such a drain still reports nil — the readers did stop — and what became
// of the backlog is the receiver's to log, from inside the hook that knows. See
// Drain.
//
// A nil StopReader is true: for a receiver whose reads block on the read
// context, cancelling it *is* stopping at the source, and there is nothing to
// ask the broker.
//
// There is no error return on purpose. The gate acts on the one bit, and a
// receiver that could not ask its broker has a protocol-specific thing to say
// about what becomes of the messages — which belongs in its own log line, in its
// own vocabulary, not in an error the gate would have to decide whether to
// report, swallow, or join with an unrelated timeout.
//
// It runs off the gate's lock, bounded by the ctx it is given: a round trip that
// held the lock would block Stop behind a broker that has stopped answering,
// which is the failure the whole bound exists to prevent. That ctx is derived
// from the drain's, and is also cancelled by a Stop that overtakes the drain, so
// a cancel cannot outlive the stop that made it pointless.
type StopReader func(ctx context.Context) (stopped bool)

// Abandon drops a delivery from the unsettled count because no settle is ever
// coming for it: a message that failed to decode and so never reached the
// configuration, or one handed to a subscriber that only observes and therefore
// settles nothing.
//
// **Not for deferring.** The count comes down by itself wherever a settle
// happens (see Track), and a deferred Abandon releases the delivery while
// something downstream — an async queue, a bus hop — is still carrying it. The
// real settle's release is then swallowed by the guard, the count sits one too
// low, and a shutdown stops waiting with work still outstanding. Call it only on
// the paths that reach no settle at all.
type Abandon func()

// cycle is one read cycle: the contexts it runs on and the readers it spawned.
//
// It is a value of its own rather than a handful of fields on the gate so that a
// reader can only ever report its own cycle finished. A receiver restarts — a
// channel recovery is Stop followed by Start — and a reader abandoned by one
// cycle's Stop can return long afterwards. Counting it against whatever cycle is
// current would close a live cycle's done channel, and a closed done channel is
// how every question here is answered.
type cycle struct {
	done chan struct{}

	// retired is closed by the Stop that took this cycle, once that Stop has
	// finished with it — including its retire hook. Made and published under
	// DrainGate.mu by that Stop, together with DrainGate.retiring, so a waiter
	// that found this cycle retiring can read the channel safely off the lock.
	// Nil until then, and never reassigned: a cycle is taken once.
	//
	// It lives here rather than on the gate because it is this cycle's state.
	// A waiter wants to know that the Stop which took *its* cycle has finished,
	// and a gate-wide field answers for whichever cycle was taken last.
	retired chan struct{}

	// readers is how many of the goroutines Start spawned have not yet
	// returned. Guarded by DrainGate.mu, and set before any of them is
	// spawned: a count raised after the fact has a window in which a drain
	// finds zero, returns at once, and reports a clean drain of a loop that
	// had not started.
	readers int

	// stopRead ends reading; stopWork cancels the context every delivery and
	// every settle rides on. Reading's context is derived from work's, so
	// cancelling work ends reading too, and a Stop that was not preceded by a
	// Drain still ends the loop. Passing the read context to a delivery would
	// mean the fallback cancelled the work it was ending, and cancelled the
	// acknowledgement that work was about to produce.
	//
	// stopRead is taken — cleared — by the Drain that stops reading, which is
	// what makes a second Drain able to tell that reading has already stopped.
	stopRead context.CancelFunc
	stopWork context.CancelFunc
}

// hook is a live StopReader's cancel, held so a Stop can end it. A pointer
// because funcs are not comparable and the gate has to recognise its own.
type hook struct{ cancel context.CancelFunc }

// CycleID names the read cycle one Start installed, so that a caller can end
// the cycle it started and leave a newer one alone. See StopCycle.
//
// Distinct for every Start, comparable, and safe to keep after the cycle has
// gone: what it keeps reachable is the cycle's own bookkeeping — a few channels
// and the cancel funcs of contexts a stop has already cancelled — and nothing
// that has to be released or that holds any resource of the receiver's open.
//
// The zero value names no cycle, and StopCycle rejects it rather than reading it
// as "whatever is current". A caller holding one either never captured the id or
// has already given the cycle up, and both are the mistake a scoped stop exists
// to prevent.
// The gate is carried so that StopCycle can refuse an id from another gate.
// Cycles are distinct across gates, so such an id would never match the current
// cycle and would fall through to the stale-id answer — which would be read off
// another receiver's cycle and reported under this one's name.
type CycleID struct {
	g *DrainGate
	c *cycle
}

// Valid reports whether id names a cycle, which is false only for the zero
// value. It says that a Start once succeeded, not that the cycle is still
// installed: it stays true after the cycle has been stopped. For "is anything
// running now", ask the gate — StartRefusal.
func (id CycleID) Valid() bool { return id.c != nil }

// DrainGate carries the lifecycle every receiver shares: two contexts, the
// bookkeeping a bounded drain needs, and the count of what is still owed.
//
// The sequence is Start, then Drain(ctx) with a deadline, then Stop. Each is
// safe to call out of order, twice, or not at all, and each says what it found
// rather than assuming what went before. Create one with NewDrainGate.
//
// A caller undoing its own work — a connect rolling back, a recovery whose
// connection was replaced — ends the cycle it installed with StopCycle rather
// than Stop. Stop ends whichever cycle is installed when it runs, which in a
// client with several goroutines that start receivers is not the same thing.
//
// # Never call a gate from inside its own loop or retire
//
// Drain and Stop wait for the readers to return, so a reader that stops its own
// receiver waits for itself. retire runs before a second Stop is released, so a
// retire that stops again waits for the Stop it is part of — and so does a
// retire that calls AwaitStopped, which waits on a channel its own Stop closes
// once the retire it is running has returned. That one is worth naming because
// ErrStopping's remedy invites it: the wait belongs in the connect path that was
// refused, not in the teardown the refusal is waiting for. Both hang, and a
// Drain called from a reader does worse than hang the one goroutine: it burns
// its whole budget and then gives up on the cycle, and every later waiter gives
// up with it. Start does not hang, but it is refused — it finds the cycle it is
// being called from.
//
// Stopping on noticing that the broker has hung up is the natural thing to reach
// for from inside a loop, because a closed delivery channel is what that looks
// like from in there. Return from the loop instead, and leave the stopping to
// whoever owns the gate: signal the client, or spawn a goroutine to do it. The
// recovery paths that stop a receiver already run on their own goroutines, which
// is why this has not bitten anyone yet.
type DrainGate struct {
	// name is the receiver's identity, and prefixes every error this gate
	// returns: `rabbitmq receiver "orders"`, `sqs receiver "jobs"`.
	name string

	mu  sync.Mutex
	cur *cycle

	// drained says this gate has been told to stop consuming, and is the
	// reason Start refuses afterwards. Set under mu, which is what makes it a
	// guarantee rather than a hint: a client's connect and recovery paths
	// decide whether to start a receiver and then start it, and a drain
	// landing between those two steps would otherwise slip through and start
	// reading again — during the phase that waits for reading to have stopped.
	//
	// Terminal, and deliberately not a pause. Draining is a shutdown, and
	// anything short of a permanent refusal leaves a window in which a
	// reconnect puts the receiver back to consuming. It is also what makes
	// gaveUp safe to be terminal: a drain always precedes it, so no later
	// cycle can be started for its verdict to be wrongly applied to.
	drained bool

	// retiring is the cycle a Stop has taken and not yet finished with,
	// including its retire hook. A second Stop waits on that cycle's retired
	// channel rather than on the cycle's own done: its caller may start the
	// receiver again straight afterwards, and work the owner does after the
	// loop has gone must not land on the cycle after it. Nil'd by that owner,
	// so a later Stop with nothing to wait for does not wait on a channel from
	// a cycle two generations back and report a stop that stopped nothing.
	// Guarded by mu.
	//
	// It is the cycle rather than only its channel because StopCycle has to
	// tell "another Stop is finishing with the cycle I installed" — wait for it
	// — from "another Stop is finishing with somebody else's" — which is not
	// this caller's business and must not be waited on under its deadline.
	retiring *cycle

	// stopHook cancels a StopReader that is still in flight. Guarded by mu.
	stopHook *hook

	// gaveUp is closed the first time a drain's deadline passes with a
	// delivery still running. Every Stop waiting for a cycle gives up with it,
	// because the drain has already given that delivery its bounded chance,
	// and a Stop that went on waiting would hand the same stuck work the
	// unbounded wait the deadline exists to prevent.
	gaveUp     chan struct{}
	gaveUpOnce sync.Once

	// stillDelivering is the done channel of the last cycle a Drain or a Stop
	// took charge of, closed when that cycle's readers have all finished. Nil
	// until the first of them, and set by every one rather than only by one
	// that gives up — what makes it answer "no" is the channel being closed,
	// not the field being absent.
	//
	// Stop sets it as well as Drain because a client's recovery and reconnect
	// paths stop a receiver on their own goroutines, and a shutdown's Drain,
	// or another of those Stops, can arrive while one is still waiting for a
	// delivery. They find the cycle already taken, and this is how they find
	// the loop to wait for instead of reporting it gone.
	//
	// A channel rather than a flag because the question is asked a phase later
	// and the answer moves in between: a teardown runs a whole quiesce between
	// Drain and Stop, so a delivery that overran the drain's deadline by a
	// moment has very likely finished by the time Stop looks. A flag would say
	// otherwise and put an error in the log of a shutdown where nothing went
	// wrong. See stillRunning.
	stillDelivering atomic.Pointer[chan struct{}]

	// unsettled counts deliveries handed out and not yet acknowledged,
	// nacked, or abandoned. See Unsettled.
	//
	// An atomic, not a counter under mu, and the release Track hands out takes
	// no lock at all. Receivers count deliveries from inside their own
	// critical sections and release them from inside their settle ops' — so a
	// gate lock here would be a lock taken under two others, in two orders, on
	// paths neither of them can see.
	unsettled atomic.Int64
}

// NewDrainGate returns a gate for a receiver identified by name, which prefixes
// every error it returns. Give it the identity an operator would recognise in a
// log line — `redis_stream consumer "events"` rather than `consumer`.
func NewDrainGate(name string) *DrainGate {
	return &DrainGate{name: name, gaveUp: make(chan struct{})}
}

// wrap prefixes err with the receiver's identity.
func (g *DrainGate) wrap(err error) error {
	if g.name == "" {
		return err
	}
	return fmt.Errorf("%s: %w", g.name, err)
}

// Unsettled reports how many deliveries this receiver has handed out that
// nothing has settled yet.
//
// It is not the number of unacknowledged deliveries the broker is holding. A
// delivery this receiver has given up on — one whose channel went away, taking
// the only token that could have acknowledged it — is the broker's business, and
// nothing in this process is going to settle it. What this counts is the
// narrower thing a shutdown can usefully wait for: settles that are still
// coming.
func (g *DrainGate) Unsettled() int { return int(g.unsettled.Load()) }

// Drained reports whether this gate has been drained, and so whether Start will
// refuse.
//
// Advisory, and only usefully so: a drain can land immediately after the answer.
// It is worth asking before an expensive registration a drained Start would only
// refuse — never instead of reading Start's error, which is the answer taken
// under the lock that installs the cycle.
func (g *DrainGate) Drained() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.drained
}

// StartRefusal reports the error Start would return if it were called now, or
// nil if it would install a cycle.
//
// Advisory, with the same caveat as Drained and for the same reason: the answer
// can be stale by the time the caller reads it, and the one that counts is
// Start's own, taken under the lock that installs the cycle. Never branch on
// this instead of reading Start's error.
//
// It exists because registering a receiver with its broker is a round trip that
// has to happen *before* Start — the cycle must not be installed for a consumer
// that failed to register — so a refusal Start could only give afterwards is
// paid for in broker traffic, and undone in more of it. Worse than wasted, on
// some protocols: a second consumer registered under the same name as a live one
// is a channel-level error on AMQP, so a refusal that costs nothing here costs a
// channel there.
//
// Preferred over Drained for exactly that check, because it answers with the
// gate's whole state rather than one flag — and because the distinction between
// its answers is load-bearing. ErrStopping is transient and ErrAlreadyStarted is
// not, and a caller that collapses them either waits out a condition that will
// not clear or stops a receiver another goroutine is still using.
func (g *DrainGate) StartRefusal() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refuseStart()
}

// Start installs a read cycle and spawns readers goroutines running loop.
//
// Each reader is handed both contexts: readCtx, which is how it is told to stop
// reading, and workCtx, which every delivery and every settle it makes must ride
// on. A reader returns when readCtx is done — after finishing whatever it
// already has in hand, which is the whole point of draining — or when its broker
// stops sending. The cycle is finished when the last of them has returned.
//
// loop must not call this gate — see DrainGate. Returning is how a reader whose
// broker has hung up stops its receiver; calling Stop from in there waits for
// itself.
//
// parent must outlive the deliveries, not the call that starts them. The work a
// delivery triggers runs long after Start has returned, and its acknowledgement
// may be made several bus hops away, so a connect-scoped or request-scoped
// parent cancels in-flight work and the settles it owed — invisibly, because the
// happy path still works. Pass the component's life context, or
// context.Background().
//
// A second Start without an intervening Stop returns ErrAlreadyStarted, and one
// after a Drain returns ErrDrained — including on a gate that had not started
// when the drain reached it.
//
// Do the broker I/O that registers the receiver *before* calling this, and treat
// a refusal as a reason to undo it. The refusal and the installation are one
// critical section, so a drain cannot land between them; it can land during the
// registration, and then Start refuses a receiver the drain has already answered
// for.
//
// The CycleID it returns names the cycle it installed. Keep it, and end that
// cycle with StopCycle rather than Stop wherever the caller is undoing its own
// work — a connect rolling back, a recovery finding its connection replaced.
// Zero on every refusal, and there is nothing to stop.
func (g *DrainGate) Start(parent context.Context, readers int, loop func(readCtx, workCtx context.Context)) (CycleID, error) {
	if readers < 1 {
		// Not normalised to one. A cycle with no readers has a done channel
		// nothing will ever close, so every drain burns its whole deadline,
		// every stop reports a delivery still running, and the refusal is
		// permanent — a configuration error that presents as a hung shutdown.
		return CycleID{}, g.wrap(fmt.Errorf("start: readers must be at least 1, not %d", readers))
	}
	if loop == nil {
		return CycleID{}, g.wrap(errors.New("start: loop must not be nil"))
	}

	workCtx, stopWork := context.WithCancel(parent)
	readCtx, stopRead := context.WithCancel(workCtx)
	cyc := &cycle{
		done:     make(chan struct{}),
		readers:  readers,
		stopRead: stopRead,
		stopWork: stopWork,
	}

	g.mu.Lock()
	if err := g.refuseStart(); err != nil {
		g.mu.Unlock()
		// Cancelled rather than left to the garbage collector: these are
		// children of the caller's context, and an uncancelled child stays
		// registered with its parent for as long as the parent lives.
		stopRead()
		stopWork()
		return CycleID{}, err
	}
	g.cur = cyc
	// stillDelivering is deliberately left as it is. refuseStart has already
	// established that no earlier cycle can still be running, and a closed
	// channel answers stillRunning the same way nil does — until this cycle's
	// own Drain or Stop replaces it. Clearing it here would look like the
	// load-bearing step and would not be one.
	g.mu.Unlock()

	// Spawned after the lock is released, and safe to be: the readers are
	// already counted, so a drain that lands in this window finds a cycle to
	// wait for. Its cancel reaches the readers as they start, each returns at
	// once, and the drain is clean — which it is, no delivery having been made.
	for i := 0; i < readers; i++ {
		go func() {
			defer g.readerDone(cyc)
			loop(readCtx, workCtx)
		}()
	}
	return CycleID{g: g, c: cyc}, nil
}

// refuseStart reports why a cycle may not be installed, or nil when one may.
// Called with g.mu held.
//
// A drain is checked before "already started", because after a drain it is the
// more specific and more useful answer: a drained receiver is still started
// until Stop runs, and reporting that would send a caller looking for a
// double-Start that did not happen.
//
// A Stop still finishing with the previous cycle is the third, and it is not
// covered by the second: Stop gives up the cycle before it waits for the
// readers, so that a stuck delivery cannot keep another Stop waiting
// indefinitely. A client's recovery and reconnect paths run on their own
// goroutines, so the one that starts is not the one that stopped, and without
// this a Start landing in that window installs a second cycle over a live one.
// See ErrStopping.
//
// There is deliberately no fourth check for a reader abandoned by an earlier
// cycle. Abandoning one takes a drain that timed out, and a drain sets drained,
// so the first check already answers for it; a separate one would be
// unreachable.
func (g *DrainGate) refuseStart() error {
	if g.drained {
		return g.wrap(ErrDrained)
	}
	if g.cur != nil {
		return g.wrap(ErrAlreadyStarted)
	}
	if g.retiring != nil {
		return g.wrap(ErrStopping)
	}
	return nil
}

// readerDone records that one reader of c has returned, and closes c's done
// channel when it was the last.
func (g *DrainGate) readerDone(c *cycle) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c.readers--
	if c.readers < 0 {
		// Unreachable: Start spawns exactly c.readers goroutines and each
		// reports once, from a defer. It is a panic rather than a clamp
		// because the consequence of being wrong is silent and total — a done
		// channel closed early tells every drain and every stop that a loop
		// with deliveries in flight has finished.
		panic("bus: DrainGate reader reported finished more than once")
	}
	if c.readers == 0 {
		close(c.done)
	}
}

// stillRunning reports whether a delivery a drain gave up on is running *now*,
// rather than whether one ever was.
func (g *DrainGate) stillRunning() bool {
	p := g.stillDelivering.Load()
	if p == nil {
		return false
	}
	return !closed(*p)
}

// closed reports whether ch has been closed, without waiting for it to be.
func closed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// giveUp records that a drain's deadline passed with a delivery still running,
// which is what every later waiter gives up with.
//
// Asked whether the readers are still going rather than told, because it is
// terminal: a drain can reach its deadline on a cycle whose readers have in
// fact finished — one that fell back on cancelling does not get to call that a
// clean drain, and says so — and recording that as a delivery nothing may wait
// for any more would be a verdict on nothing.
func (g *DrainGate) giveUp(done chan struct{}) {
	if closed(done) {
		return
	}
	g.gaveUpOnce.Do(func() { close(g.gaveUp) })
}

// Drain stops the receiver reading and waits for its readers to finish what they
// already have. It leaves everything else alone: the connection stays open, no
// settle token is retired, and every delivery already handed out can still be
// acknowledged — so a message still travelling through a queue downstream
// settles normally when the work lands.
//
// That is what separates it from Stop, and on a protocol whose settle tokens
// belong to a connection it is the whole point: giving up the connection to stop
// consuming would invalidate every outstanding acknowledgement in the act of
// stopping.
//
// stopReading is where each protocol's own way of stopping goes, and nil is the
// ordinary one — cancel the context the reads block on. See StopReader.
//
// Bounded by ctx, which the caller sizes, because a delivery runs user-supplied
// work. A drain that reaches its deadline reports it and gives up on the
// delivery; every later wait for that delivery gives up with it, rather than
// handing the same stuck work a second, unbounded chance.
//
// Safe to call before Start, after Stop, or twice — though a second call after
// one that timed out reports ErrStillDelivering rather than a clean drain, for
// as long as the delivery it gave up on is still running. Not safe from inside
// the loop it is draining, or from a retire; see DrainGate.
//
// Terminal: Start refuses afterwards, including on a gate that had not started.
//
// Not scoped to a cycle, and deliberately — there is no DrainCycle to go with
// StopCycle. A drain is the receiver shutting down rather than one cycle of it
// ending, which is the same reason it is terminal.
func (g *DrainGate) Drain(ctx context.Context, stopReading StopReader) error {
	g.mu.Lock()
	// Recorded first and under the lock Start takes, so a receiver that has not
	// started yet is still refused afterwards. Draining one of those is
	// otherwise a no-op that reports success, and the reconnect that was
	// half-way through starting it would then carry on.
	g.drained = true

	cyc := g.cur
	if cyc == nil || cyc.stopRead == nil {
		// Nothing was ever started, or a Stop has taken the cycle, or an
		// earlier Drain has already stopped reading. There is nothing left to
		// stop, but the readers may still be finishing a delivery, and a drain
		// is a promise that what was already sent has been handled.
		g.mu.Unlock()
		return g.awaitTakenElsewhere(ctx)
	}

	stopRead := cyc.stopRead
	cyc.stopRead = nil
	done := cyc.done

	// Published under the same lock that took stopRead, because the two
	// together are what a concurrent second Drain reads. Between them it would
	// see reading already stopped and no waiter yet, and report a clean drain
	// that has not happened.
	//
	// That window is one instruction wide and no timing test can hit it, which
	// is the reason the pairing is a critical section rather than a rule with a
	// test behind it.
	g.stillDelivering.Store(&done)

	// A hook is the only thing that needs a context of its own, so a drain
	// without one builds nothing to tear down.
	var h *hook
	hookCtx := ctx
	if stopReading != nil {
		var cancelHook context.CancelFunc
		hookCtx, cancelHook = context.WithCancel(ctx)
		h = &hook{cancel: cancelHook}
		g.stopHook = h
	}
	g.mu.Unlock()

	// asked records that the hook returned, so that one which panicked does not
	// leave a gate that is drained, has given up its cancel, and is still
	// reading — a receiver with no way left to stop.
	asked := stopReading == nil
	if h != nil {
		defer func() {
			g.mu.Lock()
			if g.stopHook == h {
				g.stopHook = nil
			}
			g.mu.Unlock()
			if !asked {
				stopRead()
			}
			h.cancel()
		}()
	}

	// Off the lock, and bounded: asking a broker to stop sending is a round
	// trip with no deadline of its own on some protocols, so against a
	// connection that has stopped answering it can outlive any budget. Holding
	// the mutex across it would block Stop behind the same wait.
	stopped := true
	if stopReading == nil {
		// The ordinary case: the reads block on the read context, so
		// cancelling it *is* stopping at the source. Nothing stays registered
		// with a broker, and nothing already sent is abandoned — a reader
		// finishes the batch it has in hand either way.
		stopRead()
	} else {
		stopped = stopReading(hookCtx)
		asked = true
		if !stopped {
			// Reading was not stopped at the source, so end the loop the other
			// way. This abandons whatever the broker had already sent — those
			// deliveries are unacknowledged, so they are redelivered rather
			// than lost, which is the same outcome as the connection dying
			// underneath us.
			stopRead()
		}
	}

	// finished reports a drain that has nothing left to wait for.
	//
	// A loop that has already finished is a clean drain whatever the clock
	// says — a delivery that completed at the deadline was handled, and a
	// timeout that races the thing it was timing out on is not a timeout.
	//
	// The guard is what keeps that from laundering a failed withdrawal into a
	// clean drain. A fallback cancel is what ended the loop, so the loop
	// finishing says nothing about the consumer the broker may still have
	// registered, nor about the deliveries it had already sent that the cancel
	// abandoned. Once the deadline has passed, that drain reports it.
	//
	// A fallback drain with budget left still reports nil, because the readers
	// did stop and nothing else happened within the bound it was given. What
	// became of the backlog is the receiver's to say, in its own words, from
	// inside the hook that knows — the gate cannot tell a redelivery from a
	// handled message.
	finished := func() bool { return stopped && closed(done) }

	// One wait, and then one decision. An answer computed inside a select arm
	// is an answer that depends on which of two ready channels the runtime
	// happened to pick, and these events arrive together as a matter of course
	// rather than as a rarity: after a fallback cancel the readers leave in
	// microseconds, so a drain whose budget was nearly gone reaches its
	// deadline and its readers' exit in the same instant. The rules below
	// decide between them, and must do it the same way every time.
	select {
	case <-done:
	case <-g.gaveUp:
	case <-ctx.Done():
	}

	if closed(done) {
		// The loop has gone, so cancelling the read context releases its node
		// rather than abandoning anything. Deliberately not done before the
		// wait: it would race the loop's own exit and cut short the backlog
		// the withdrawal exists to let it finish.
		//
		// Clean, unless a fallback cancel is what ended the readers and the
		// deadline has passed — the one case where their finishing is not the
		// drain's answer, for the reason finished() gives.
		if finished() || ctx.Err() == nil {
			stopRead()
			return nil
		}
		return g.drainTimeout(ctx)
	}

	if ctx.Err() != nil {
		// stopRead is deliberately not called. Reading was stopped at the
		// source, so the loop is finishing what the broker had already sent,
		// and cutting that short would redeliver messages this drain's whole
		// purpose was to let it handle. Stop cancels the work context, which
		// ends it either way.
		g.giveUp(done)
		return g.drainTimeout(ctx)
	}

	// Nothing left but a gaveUp: another drain's deadline passed on this same
	// cycle. Waiting on past it would be the second, unbounded chance the whole
	// bound exists to refuse — and this drain may well be the one with no
	// deadline at all. Checked after this drain's own deadline, so a drain that
	// ran out of time reports that rather than someone else's verdict.
	return g.wrap(ErrStillDelivering)
}

func (g *DrainGate) drainTimeout(ctx context.Context) error {
	return g.wrap(fmt.Errorf("drain: %w", ctx.Err()))
}

// awaitTakenElsewhere is Drain for a gate whose cycle an earlier Drain or a Stop
// has already taken charge of.
//
// It waits only when nothing has given up on the delivery yet — which is the
// case of a Stop from a recovery or reconnect path, still waiting when a
// shutdown's Drain arrives. After a drain has already timed out on it, waiting
// again would hand the stuck work a second chance to hold up the process, so it
// returns at once instead — with its own deadline if that has passed too, and
// otherwise with the condition.
func (g *DrainGate) awaitTakenElsewhere(ctx context.Context) error {
	p := g.stillDelivering.Load()
	if p == nil {
		return nil
	}
	// Not reloaded after the checks below: this Drain has set drained, so no
	// Start can install a new cycle, and whoever stores the field again stores
	// this same one.
	done := *p
	if closed(done) {
		return nil
	}

	// One wait, and then one decision, for the reason the owning drain's wait
	// gives. The gaveUp arm is what keeps this from waiting at all once a drain
	// has timed out on this delivery: it is already closed, so the select
	// returns at once.
	select {
	case <-done:
	case <-g.gaveUp:
	case <-ctx.Done():
	}

	if closed(done) {
		// A delivery that finished at the deadline was handled, so it is not a
		// timeout — whichever of the two the select happened to pick.
		return nil
	}
	if ctx.Err() != nil {
		g.giveUp(done)
		return g.drainTimeout(ctx)
	}
	// Another drain's deadline passed first. Waiting on past it would be the
	// second, unbounded chance the whole bound exists to refuse. Checked after
	// this drain's own deadline, so a drain that ran out of time reports that
	// rather than someone else's verdict.
	return g.wrap(ErrStillDelivering)
}

// Stop cancels the context every delivery and settle rides on, waits for the
// readers, and runs retire.
//
// It waits for them, so a delivery still running finishes and settles normally —
// with one exception. A Drain that timed out has already given that delivery a
// bounded chance, and it did not take it; waiting here would hand the same work
// a second wait with no bound at all. So Stop reports rather than blocking,
// because the one thing stuck work must never be able to do is stop a process
// from exiting. Whether it is *still* running is checked here rather than
// remembered from the drain, a whole phase earlier.
//
// **So a Stop with no Drain before it waits for the delivery in flight, however
// long it runs.** The bounded shutdown is Drain(ctx) and then Stop.
//
// retire is the receiver's own last act on the cycle: retiring the settle tokens
// it handed out, committing what it may still commit, telling a client library
// it is done. It runs exactly once, on the goroutine that owned the cycle, after
// the readers have finished or been given up on, and before a second Stop is
// released — which is what stops it landing after a caller has started the
// receiver again. abandoned says a delivery was still running, for the work that
// differs between the two outcomes. nil when there is none.
//
// Only the owner's runs. A Stop that found the cycle already taken has nothing
// to retire and does not run the hook it was passed, so two callers that each
// pass their own closure will see only one of them run — pass the receiver's
// one closure rather than a caller-specific one.
//
// That holds whichever Stop took the cycle. A client's recovery and reconnect
// paths call Stop on their own goroutines, and one of those can already be
// waiting when a shutdown's Drain, or another Stop, arrives. Every Stop waits on
// the one live cycle — the one it took, or the one another Stop took — until it
// finishes or a drain's deadline has passed. A Stop that returned early instead
// would let its caller start a second cycle over the top of the first.
//
// Safe to call before Start (nothing to do) or repeatedly; repeated calls repeat
// the answer, as Drain's do. Not safe from inside the loop it is stopping, or
// from the retire it is running; see DrainGate. Returns ErrStillDelivering,
// wrapped, when it left a delivery running.
//
// # Whatever is current is a choice
//
// This stops the cycle that is installed when it runs, which is not necessarily
// the one its caller started. That is right for a caller whose business is the
// receiver rather than one cycle of it — a client shutting down, or a recovery
// making sure whatever came before is gone before it starts its own. It is wrong
// for a caller undoing its own work, and in a client where several paths start
// receivers it is how one path comes to end another's cycle. Those callers want
// StopCycle.
func (g *DrainGate) Stop(retire func(abandoned bool)) error {
	return g.stop(nil, retire)
}

// StopCycle is Stop confined to one cycle: the one this caller installed, named
// by the CycleID its Start returned. A newer cycle is left alone.
//
// It exists because the paths that start a receiver are not the paths that own
// it. A client opens channels on a connect, repairs one on a channel error and
// replaces all of them on a reconnect, each on its own goroutine, and each has
// to be able to undo what it did — a connect cleaning up a later failure, a
// recovery finding its connection replaced under it. With Stop, whichever of
// them ran last ends the cycle another had just installed, and the receiver is
// left registered with its broker and reading nothing: the channel is healthy,
// so no close notification fires, and nothing restarts it until the next channel
// error. The queue is silently not consumed.
//
// Three cases, decided under the lock that takes the cycle:
//
//   - This caller's cycle is the one installed: identical to Stop, retire and
//     all.
//   - Another Stop has taken this caller's cycle and is still finishing with
//     it: wait for that Stop, including its retire, then report on this cycle.
//     The caller's next act is usually on the resources its loop was reading
//     from, so it must not return while that loop is alive.
//   - Neither: this caller's cycle is gone and the Stop that took it has
//     finished — Start cannot install a cycle until that is true — so there is
//     nothing to do and nothing to wait for.
//
// Only the first case runs retire, cancels a drain's in-flight StopReader, or
// touches the gate at all. A StopCycle that owns nothing leaves the current
// cycle's drain alone, which is the whole point.
//
// So pass the receiver's own retire, not one closed over this caller's work:
// in the other two cases the retire that runs is the one the Stop that took the
// cycle passed, and anything only this call knew how to release is never
// released. Settle tokens belong to the cycle, which is why every caller in
// practice passes the same func.
//
// The error reports on the *named* cycle: ErrStillDelivering, wrapped, if its
// readers never finished, and nil if they did, whatever some later cycle is
// doing. A zero CycleID is an error rather than a no-op, and so is one another
// gate's Start returned; see CycleID.
func (g *DrainGate) StopCycle(id CycleID, retire func(abandoned bool)) error {
	if id.c == nil {
		return g.wrap(errors.New("stop: zero CycleID names no cycle"))
	}
	if id.g != g {
		// An unnamed gate has no identity to report, and wrap already drops the
		// prefix for one, so say which gate it is only when it can be said.
		whose := "another gate"
		if id.g.name != "" {
			whose = id.g.name
		}
		return g.wrap(fmt.Errorf("stop: CycleID belongs to %s, not this one", whose))
	}
	return g.stop(id.c, retire)
}

// AwaitStopped waits, bounded by ctx, for a Stop that is still finishing with a
// previous cycle — which is exactly the condition ErrStopping reports, and the
// only one it answers. It stops nothing and installs nothing.
//
// A Start refused that way is worth retrying, and this is how to wait for it:
// Stop would wait too, but a Stop is not a wait, and the cycle it ends if the
// refusal clears first is some other path's. Returns nil when there is nothing
// to wait for, or once the owner has finished — including an owner that gave up
// on a stuck delivery, since a drain that timed out releases it.
//
// Advisory, like Drained and StartRefusal: the answer can be stale by the time
// Start reads it, and another Stop can arrive in between. Retry on what Start
// returns, not on the strength of this.
func (g *DrainGate) AwaitStopped(ctx context.Context) error {
	g.mu.Lock()
	retiring := g.retiring
	g.mu.Unlock()

	if retiring == nil {
		return nil
	}
	// One wait, and then one decision, for the reason the drain's waits give:
	// the two events arrive together as a matter of course rather than as a
	// rarity. A caller waiting out a stop is usually a connect retrying on a
	// budget it shares with everything else it has to do, so its deadline lands
	// on the stop it was waiting for often enough to matter — and an answer
	// taken from inside the arm would report the wait it was given as a
	// timeout, sending it back to a backoff it had just earned its way out of.
	select {
	case <-retiring.retired:
	case <-ctx.Done():
	}

	if closed(retiring.retired) {
		return nil
	}
	return g.wrap(fmt.Errorf("await stopped: %w", ctx.Err()))
}

// stop is Stop and StopCycle both. want is the cycle the caller is entitled to
// end, or nil for whichever is installed now.
func (g *DrainGate) stop(want *cycle, retire func(abandoned bool)) error {
	g.mu.Lock()
	cyc := g.cur
	if want != nil && cyc != want {
		// Not this caller's to end. Read under the same lock that installs a
		// cycle and takes one, so the answer cannot be a cycle that was
		// replaced while this call was deciding what to do about it. A decision
		// that gates an action is taken under the lock the action itself takes,
		// and the action here is declining to act.
		retiring := g.retiring
		g.mu.Unlock()

		if retiring == want {
			// Another Stop owns it and is still finishing. Safe to read off the
			// lock: retired was published under it, before retiring was.
			<-want.retired
		}
		return g.stillRunningOn(want)
	}

	var retiring *cycle
	h := g.stopHook
	g.stopHook = nil
	if cyc != nil {
		cyc.retired = make(chan struct{})
		g.retiring = cyc
		done := cyc.done
		// Published under the lock that took the cycle, for the same reason
		// Drain publishes it: a concurrent Drain or Stop reads the two
		// together, and between them would find the cycle gone and nothing to
		// wait for.
		g.stillDelivering.Store(&done)
		g.cur = nil
	} else {
		retiring = g.retiring
	}
	g.mu.Unlock()

	// A drain's request to a broker has no reason to outlive the stop that
	// overtook it: the connection it was protecting is about to go.
	if h != nil {
		h.cancel()
	}

	if cyc == nil {
		// Another Stop has the cycle, or it was never started. Wait for that
		// Stop to finish with it — including its retire — so this caller does
		// not go on to tear down what the owner is still using, nor start a
		// second cycle while the first is alive.
		//
		// Waiting on retired alone, deliberately with no gaveUp arm beside it.
		// This is the one wait in the type where such an arm would be wrong:
		// it would return *alongside* the retire it exists to wait for. It is
		// also unnecessary, because the owner's own wait has that arm — a
		// drain that gave up releases the owner, the owner runs retire, and
		// retired closes. So this wait is bounded by the owner's, and never
		// outlasts it.
		//
		// Which is to say: bounded by a drain's deadline where there is a
		// drain, and by the delivery itself where there is not — exactly as the
		// owner's is. A Stop with no Drain before it waits for the work in
		// flight however long it runs, and a second Stop waits with it. The
		// bounded shutdown is Drain(ctx) and then Stop.
		if retiring != nil {
			<-retiring.retired
			// Report on the cycle this call waited for, not on whichever cycle a
			// Drain or a Stop published last. Once the owner has finished, a
			// Start and a Drain can have stored a newer cycle's done before this
			// line is reached, and that cycle's stuck delivery is not this
			// caller's news. Same reason a stale StopCycle answers from the cycle
			// it named.
			return g.stillRunningOn(retiring)
		}
		return g.stoppedWithDeliveryRunning()
	}

	// Deferred so that a panicking retire cannot leave a second Stop waiting
	// forever, and ordered after it so that nothing a second Stop does can
	// land on the cycle while the owner is still finishing with it.
	defer func() {
		g.mu.Lock()
		if g.retiring == cyc {
			g.retiring = nil
		}
		g.mu.Unlock()
		close(cyc.retired)
	}()

	// Cancelling work cancels reading with it: the read context is derived from
	// this one, so a Stop that was not preceded by a Drain still ends the loop.
	cyc.stopWork()

	abandoned := false
	select {
	case <-cyc.done:
	case <-g.gaveUp:
		select {
		case <-cyc.done:
			// Both ready, and a delivery that finished at the deadline was
			// handled. Not abandoned.
		default:
			abandoned = true
		}
	}

	if retire != nil {
		retire(abandoned)
	}
	if abandoned {
		return g.wrap(fmt.Errorf("stopped while %w", ErrStillDelivering))
	}
	return nil
}

func (g *DrainGate) stoppedWithDeliveryRunning() error {
	if !g.stillRunning() {
		return nil
	}
	return g.wrap(fmt.Errorf("stopped while %w", ErrStillDelivering))
}

// stillRunningOn is stoppedWithDeliveryRunning for a stop that owned nothing
// but knows which cycle its answer is about: it reports on that cycle rather
// than on whichever cycle a Drain or a Stop published last.
//
// The distinction is the point of having the id, and it holds equally for an
// untied Stop that waited out the cycle's owner. After a restart
// stillDelivering holds a later cycle, and reporting that to this caller would
// put another cycle's stuck delivery in its error — or, the other way round,
// call its own abandoned delivery clean.
func (g *DrainGate) stillRunningOn(c *cycle) error {
	if closed(c.done) {
		return nil
	}
	return g.wrap(fmt.Errorf("stopped while %w", ErrStillDelivering))
}

// Track returns a Settler over ops and the Abandon that drops the delivery from
// the unsettled count.
//
// Handing a settler out is what makes a delivery unsettled, so the count rises
// here rather than at the delivery's other end. What it is for is the phase
// between Drain and Stop: a delivery an async queue is still carrying is
// acknowledged long after the loop that received it has stopped, and the
// acknowledgement has to find its connection open when it does.
//
// Reporting it is all the gate does. Whoever runs that phase decides how long
// to allow and what to do when it expires — it is waiting on everything at once
// and holds the budget — so a receiver exposes this and does not wait on it
// itself.
//
// **The count comes down by itself**, wherever the protocol says the delivery
// has left this receiver's books:
//
//   - after Ack and after Nack, whether or not they reached the broker. A
//     delivery whose acknowledgement did not arrive is genuinely still
//     unsettled, but the count exists to tell a shutdown when to stop waiting,
//     and waiting longer for a broker that is refusing acknowledgements does not
//     produce one.
//   - on a Valid that answers false. The settler asks before every settle and
//     every keepalive and abandons the delivery when the answer is no — never
//     reaching Ack or Nack. Without releasing here the count would hold a
//     delivery whose token has gone, and hold it forever: every later shutdown
//     would spend its whole budget waiting for an acknowledgement that cannot be
//     sent, and warn about a message nobody is carrying.
//
// Guarded, so each delivery is released once however many of those happen. That
// is not belt and braces: NewSettler deduplicates settles but releases its claim
// when an op returns an error, so a failed Ack can be retried and reach Ack a
// second time — and a keepalive that finds the token stale, then a settle that
// finds the same, asks Valid twice.
//
// Use the returned Abandon only where no settle is coming at all; see Abandon.
// A delivery that must not be counted — one that arrived without the token it
// would take to settle it — is NewSettler directly, and nothing to abandon.
func (g *DrainGate) Track(ops SettleOps, opts ...SettlerOption) (Settler, Abandon) {
	t := &trackedOps{ops: ops, gate: g}
	g.unsettled.Add(1)
	return NewSettler(t, opts...), t.release
}

// trackedOps is one delivery's protocol verbs with the unsettled count's
// bookkeeping around them.
type trackedOps struct {
	ops  SettleOps
	gate *DrainGate

	// released guards the count against being decremented twice for one
	// delivery. See Track.
	released atomic.Bool
}

// release drops this delivery from the count, once. It takes no lock: see
// DrainGate.unsettled.
func (t *trackedOps) release() {
	if t.released.CompareAndSwap(false, true) {
		t.gate.unsettled.Add(-1)
	}
}

// Ack settles the delivery and releases it. Deferred, so a broker call that
// panics does not leave the delivery counted forever.
func (t *trackedOps) Ack(ctx context.Context) error {
	defer t.release()
	return t.ops.Ack(ctx)
}

func (t *trackedOps) Nack(ctx context.Context, reason string) error {
	defer t.release()
	return t.ops.Nack(ctx, reason)
}

// Keepalive does not release: extending a lease is the opposite of being
// finished with a delivery. A keepalive that finds the token stale releases, and
// does so through Valid, which the settler asks first.
func (t *trackedOps) Keepalive(ctx context.Context) (bool, error) {
	return t.ops.Keepalive(ctx)
}

// Valid releases the delivery when the token has gone, because that is where it
// stops being this receiver's to settle. See Track.
func (t *trackedOps) Valid() (bool, string) {
	ok, reason := t.ops.Valid()
	if !ok {
		t.release()
	}
	return ok, reason
}

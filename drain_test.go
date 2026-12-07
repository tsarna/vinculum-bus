package bus

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The rules these tests pin are the ones that cost a review round each, across
// four receivers, before the lifecycle became one type. Each is a property of
// the lifecycle rather than of a transport, and none of them is visible from the
// API surface — which is why they are tested here rather than being left to be
// rediscovered receiver by receiver.

// settleWait bounds a wait for something that should happen promptly. Generous
// on purpose: these tests prove that a bound exists, not what it is, and a tight
// upper bound is how a concurrency test becomes a flaky one.
const settleWait = 2 * time.Second

// shortDeadline is the budget a drain is given when the test wants it to run
// out.
const shortDeadline = 50 * time.Millisecond

// gateHarness drives a DrainGate the way a receiver does: a gate, readers whose
// exit the test controls, and a record of what those readers saw.
type gateHarness struct {
	t    *testing.T
	gate *DrainGate

	// obeyRead makes a reader return when its read context is cancelled, which
	// is what an ordinary one does. Left false, a reader returns only when
	// release is closed — a delivery in flight that nothing can interrupt,
	// which is the case every bound in the gate exists for.
	obeyRead bool

	release     chan struct{}
	releaseOnce sync.Once
	entered     chan struct{}
	exited      chan struct{}

	mu            sync.Mutex
	readCtx       context.Context
	workCtx       context.Context
	readErrAtExit error
	sawReadErr    bool
	cycle         CycleID
}

func newGateHarness(t *testing.T, name string) *gateHarness {
	h := &gateHarness{
		t:       t,
		gate:    NewDrainGate(name),
		release: make(chan struct{}),
		entered: make(chan struct{}, 16),
		exited:  make(chan struct{}, 16),
	}
	// Whatever the test asserts, no reader outlives it.
	t.Cleanup(h.releaseLoops)
	return h
}

func (h *gateHarness) start(readers int) error {
	// context.Background rather than the test's: the gate's own cancels are
	// then the only thing that can end a reader, which is what is under test.
	id, err := h.gate.Start(context.Background(), readers, h.loop)
	h.mu.Lock()
	h.cycle = id
	h.mu.Unlock()
	return err
}

// cycleID is the id of the cycle the last start installed, zero if that start
// was refused.
func (h *gateHarness) cycleID() CycleID {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cycle
}

func (h *gateHarness) loop(readCtx, workCtx context.Context) {
	h.mu.Lock()
	h.readCtx, h.workCtx = readCtx, workCtx
	h.mu.Unlock()

	h.entered <- struct{}{}

	if h.obeyRead {
		select {
		case <-readCtx.Done():
		case <-h.release:
		}
	} else {
		<-h.release
	}

	h.mu.Lock()
	h.readErrAtExit, h.sawReadErr = readCtx.Err(), true
	h.mu.Unlock()

	h.exited <- struct{}{}
}

func (h *gateHarness) releaseLoops() { h.releaseOnce.Do(func() { close(h.release) }) }

func (h *gateHarness) waitEntered(n int) {
	h.t.Helper()
	h.drain(h.entered, n, "readers to start")
}

func (h *gateHarness) waitExited(n int) {
	h.t.Helper()
	h.drain(h.exited, n, "readers to finish")
}

// waitQuiet waits until the gate itself has noticed that the readers have
// finished.
//
// A reader reports its own exit one lock acquisition before the gate's
// bookkeeping has run, so a test that means "the quiesce finished" — which is a
// whole teardown phase in the real thing — has to ask the gate rather than the
// reader. Only meaningful once a Drain or a Stop has taken charge of the cycle.
func (h *gateHarness) waitQuiet() {
	h.t.Helper()
	require.Eventually(h.t, func() bool { return !h.gate.stillRunning() }, settleWait, time.Millisecond,
		"the gate should have noticed its readers finishing")
}

func (h *gateHarness) drain(ch chan struct{}, n int, what string) {
	h.t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-ch:
		case <-time.After(settleWait):
			h.t.Fatalf("timed out waiting for %s (%d of %d)", what, i+1, n)
		}
	}
}

func (h *gateHarness) contexts() (readCtx, workCtx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.readCtx, h.workCtx
}

// readErrAsLoopExited reports the read context's error as the loop returned,
// which is how a test asks whether the gate cancelled reading out from under a
// reader that was still finishing what it had.
func (h *gateHarness) readErrAsLoopExited() (error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.readErrAtExit, h.sawReadErr
}

// returnsWithin runs fn and fails if it has not returned in time. It is what
// turns "this must be bounded" into an assertion rather than a test that hangs
// until the whole package times out.
func returnsWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

// The ordinary shutdown: stop reading, let the readers finish, then give up the
// resources. Nothing was in flight, so nothing is reported.
func TestDrainGateOrdinaryShutdown(t *testing.T) {
	h := newGateHarness(t, `test receiver "ordinary"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	require.NoError(t, h.gate.Drain(t.Context(), nil))
	h.waitExited(1)

	var abandoned bool
	var retires int
	require.NoError(t, h.gate.Stop(func(a bool) { retires++; abandoned = a }))
	assert.Equal(t, 1, retires, "retire should run on a clean stop too")
	assert.False(t, abandoned)
	assert.Zero(t, h.gate.Unsettled())
}

// A bound applied *after* the blocking call is not a bound.
//
// Asking a broker to stop sending is a round trip with no deadline of its own on
// some protocols, so against a connection that has stopped answering it can
// outlive any budget. The drain's deadline has to cover it, not start after it.
func TestDrainGateDeadlineCoversTheStopReader(t *testing.T) {
	h := newGateHarness(t, `test receiver "stuck broker"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	// A broker that never answers, and a delivery that never finishes: if the
	// deadline did not cover the hook, nothing here would ever return.
	stopReading := func(ctx context.Context) bool {
		<-ctx.Done()
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()

	var err error
	start := time.Now()
	returnsWithin(t, settleWait, "Drain against an unanswering broker", func() {
		err = h.gate.Drain(ctx, stopReading)
	})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
	assert.GreaterOrEqual(t, elapsed, shortDeadline, "the drain should have spent its budget, not given up early")
}

// A drain that fell back on cancelling reports its deadline, even though the
// readers have demonstrably finished by the time it looks.
//
// The cancel is what ended them, so their finishing says nothing about the
// consumer the broker may still have registered, and nothing about the
// deliveries already sent that the fallback abandoned. This is the one case
// where a finished loop does *not* beat an expired deadline, and the hook makes
// it deterministic: it ends the readers, waits for the gate to see it, and only
// then lets the budget run out — so the clean answer is there for the taking and
// must not be taken.
func TestDrainGateFallbackCancelOutranksAFinishedLoop(t *testing.T) {
	h := newGateHarness(t, `test receiver "fell back"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stopReading := func(context.Context) bool {
		h.releaseLoops()
		h.waitQuiet()
		cancel()
		return false // the broker could not be told
	}

	var err error
	returnsWithin(t, settleWait, "Drain after a failed withdrawal", func() {
		err = h.gate.Drain(ctx, stopReading)
	})

	require.Error(t, err, "a drain that abandoned the broker's backlog must not report a clean drain")
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
}

// Within its bound, though, that same drain reports nil: the readers did stop,
// and what became of the backlog is the receiver's to log from inside the hook
// that knows. The gate cannot tell a redelivery from a handled message.
func TestDrainGateFallbackCancelWithBudgetLeftIsClean(t *testing.T) {
	h := newGateHarness(t, `test receiver "fell back in time"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	// A long budget, so only the fallback can end this.
	require.NoError(t, h.gate.Drain(context.Background(), func(context.Context) bool { return false }))
	h.waitExited(1)
}

// The deadline still covers the hook, and the fallback still ends the readers
// for a hook that could not stop them itself.
func TestDrainGateFallbackCancelEndsTheReaders(t *testing.T) {
	h := newGateHarness(t, `test receiver "fallback"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The broker could not be told in time, and says so. By the time the gate
	// looks, its budget is gone and the reader is about to leave through the
	// cancelled read context.
	stopReading := func(context.Context) bool {
		cancel()
		return false
	}

	var err error
	returnsWithin(t, settleWait, "Drain after a failed withdrawal", func() {
		err = h.gate.Drain(ctx, stopReading)
	})

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)

	// And the fallback did end the loop, which is the other half of the
	// contract: a hook that cannot stop reading does not have to remember to.
	h.waitExited(1)
}

// A timeout that races the thing it was timing out on is not a timeout.
//
// Reading was stopped at the source and the readers have finished, so the drain
// did what it promised; the clock running out in the same instant does not
// unmake that. Both answers are available here, and the gate must give the same
// one every time.
func TestDrainGateFinishedLoopBeatsAnExpiredDeadline(t *testing.T) {
	// Repeated because what is being asserted is the absence of a coin flip.
	for i := 0; i < 50; i++ {
		h := newGateHarness(t, `test receiver "tie"`)
		require.NoError(t, h.start(1))
		h.waitEntered(1)

		ctx, cancel := context.WithCancel(context.Background())

		// The withdrawal succeeds, the readers finish, and only then does the
		// budget run out — so both answers are available to the gate before it
		// looks at either.
		stopReading := func(context.Context) bool {
			h.releaseLoops()
			h.waitQuiet()
			cancel()
			return true
		}

		require.NoError(t, h.gate.Drain(ctx, stopReading), "iteration %d", i)
		cancel()
	}
}

// The same rule where only a race can reach it: the readers finish and the
// deadline expires while the gate is already waiting on both.
//
// The deterministic sibling above covers the check made before the wait; this
// covers the one inside it, which no test can force. Run it with -count to make
// the race worth something.
//
// The assertion has to be one-sided, because a drain that genuinely ran out of
// time before the readers finished is entitled to say so. What is asserted is
// that the gate converges whichever way the race went: the only error it may
// report is its own deadline, and once the readers have finished a further drain
// and a stop both come back clean — the answer being asked again rather than
// remembered from the race.
func TestDrainGateTimeoutDoesNotRaceTheReaders(t *testing.T) {
	for i := 0; i < 100; i++ {
		h := newGateHarness(t, `test receiver "racing"`)
		require.NoError(t, h.start(1))
		h.waitEntered(1)

		ctx, cancel := context.WithCancel(context.Background())

		var wg sync.WaitGroup
		gun := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-gun; h.releaseLoops() }()
		go func() { defer wg.Done(); <-gun; cancel() }()
		close(gun)

		err := h.gate.Drain(ctx, nil)
		wg.Wait()
		h.waitExited(1)
		h.waitQuiet()

		if err != nil {
			require.True(t, errors.Is(err, context.Canceled),
				"iteration %d: the only thing a drain may report here is its own deadline: %v", i, err)
		}
		// Whichever way the race went, the readers have finished by now — so
		// the gate must say so, rather than carry the race's verdict forward.
		require.NoError(t, h.gate.Drain(context.Background(), nil), "iteration %d", i)
		require.NoError(t, h.gate.Stop(nil), "iteration %d", i)
		cancel()
	}
}

// A decision that gates an action must be taken under the lock the action takes.
//
// Clearing "reading has stopped" and publishing the loop to wait for are one
// critical section, because a concurrent drain reads them together. Between them
// it would find reading already stopped and no loop to wait for, and report a
// clean drain of a receiver with a delivery in flight.
func TestDrainGateConcurrentDrainsNeverReportACleanDrain(t *testing.T) {
	h := newGateHarness(t, `test receiver "concurrent"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	const drainers = 8
	errs := make([]error, drainers)
	var wg sync.WaitGroup
	for i := 0; i < drainers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
			defer cancel()
			errs[i] = h.gate.Drain(ctx, nil)
		}(i)
	}
	wg.Wait()

	// The delivery never finished, so not one of them drained cleanly —
	// whichever of them took the cycle.
	for i, err := range errs {
		assert.Error(t, err, "drainer %d reported a clean drain of a receiver with a delivery in flight", i)
	}

	// And once it does finish, the answer changes, because it is asked again
	// rather than remembered.
	h.releaseLoops()
	h.waitExited(1)
	h.waitQuiet()
	assert.NoError(t, h.gate.Drain(context.Background(), nil))
}

// A Start racing a Drain is the window a client's reconnect path lives in: it
// decides whether to start a receiver and then starts it, and a drain can land
// between those two steps. Whoever wins, the gate must end up drained, with no
// reader left behind and no way back to consuming.
func TestDrainGateStartRacingDrain(t *testing.T) {
	for i := 0; i < 100; i++ {
		h := newGateHarness(t, `test receiver "racing start"`)
		h.obeyRead = true

		var startErr, drainErr error
		gun := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); <-gun; startErr = h.start(1) }()
		go func() { defer wg.Done(); <-gun; drainErr = h.gate.Drain(context.Background(), nil) }()
		close(gun)
		wg.Wait()

		if startErr != nil {
			assert.ErrorIs(t, startErr, ErrDrained, "iteration %d: the only reason to refuse here is the drain", i)
		} else {
			// Started, so a reader exists — and the drain is what ends it,
			// whether it arrived before the cycle was installed or after.
			h.waitEntered(1)
			h.waitExited(1)
		}
		assert.NoError(t, drainErr, "iteration %d: nothing was in flight, so the drain is clean", i)

		assert.True(t, h.gate.Drained())
		assert.ErrorIs(t, h.start(1), ErrDrained, "iteration %d: draining is terminal", i)
		assert.NoError(t, h.gate.Stop(nil), "iteration %d", i)
	}
}

// "Is a delivery still running" is checked, never remembered from a phase ago.
//
// A teardown runs a whole quiesce between Drain and Stop, so a delivery that
// overran the drain's deadline by a moment has very likely finished by the time
// Stop looks. Remembering the drain's verdict would put an error in the log of a
// shutdown where nothing went wrong.
func TestDrainGateStopChecksRatherThanRemembers(t *testing.T) {
	h := newGateHarness(t, `test receiver "quiesced"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	require.Error(t, h.gate.Drain(ctx, nil), "the drain should have given up on the delivery")

	// The quiesce: the delivery finishes after the drain gave up on it.
	h.releaseLoops()
	h.waitExited(1)
	h.waitQuiet()

	var abandoned bool
	require.NoError(t, h.gate.Stop(func(a bool) { abandoned = a }))
	assert.False(t, abandoned, "the delivery had finished by the time Stop looked")
}

// A Stop that follows a drain which gave up does not wait. The drain already
// gave that delivery a bounded chance and it did not take it; waiting here would
// hand the same stuck work a second wait with no bound at all, and the one thing
// stuck work must never be able to do is stop a process from exiting.
func TestDrainGateStopAfterATimedOutDrainDoesNotWait(t *testing.T) {
	h := newGateHarness(t, `test receiver "gave up"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	require.Error(t, h.gate.Drain(ctx, nil))

	var abandoned bool
	var err error
	returnsWithin(t, settleWait, "Stop after a drain that gave up", func() {
		err = h.gate.Stop(func(a bool) { abandoned = a })
	})

	assert.ErrorIs(t, err, ErrStillDelivering)
	assert.True(t, abandoned, "retire should be told the delivery was still running")
}

// A drain that ran out of time reports that, rather than the verdict of whoever
// gave up on this delivery before it.
//
// Both are errors, so nothing downstream behaves differently — but one of them
// is what gets logged, and "drain: context deadline exceeded" against a
// component names a budget an operator can change. ErrStillDelivering in its
// place describes someone else's drain and sends them looking for the wrong
// thing.
func TestDrainGateADrainOutOfTimeReportsItsOwnDeadline(t *testing.T) {
	h := newGateHarness(t, `test receiver "two drains"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	// The first drain takes the cycle, runs out of time on the reader, and
	// gives up on it.
	first, cancelFirst := context.WithTimeout(context.Background(), shortDeadline)
	defer cancelFirst()
	require.Error(t, h.gate.Drain(first, nil))

	// The second finds the cycle taken and the delivery given up on, with its
	// own budget already gone.
	second, cancelSecond := context.WithCancel(context.Background())
	cancelSecond()

	var err error
	returnsWithin(t, settleWait, "a second drain with no budget left", func() {
		err = h.gate.Drain(second, nil)
	})

	assert.ErrorIs(t, err, context.Canceled, "got %v", err)
}

// A Stop with no Drain before it waits for the delivery in flight, however long
// it runs. That is what makes an ordinary shutdown not redeliver its last
// message, and it is why the bounded shutdown is Drain(ctx) and then Stop.
func TestDrainGateStopWithNoDrainWaitsForTheReader(t *testing.T) {
	h := newGateHarness(t, `test receiver "patient"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	var exited atomic.Bool
	stopped := make(chan error, 1)
	go func() {
		err := h.gate.Stop(nil)
		// Read after Stop returned, so the assertion below is about ordering
		// rather than about timing.
		if !exited.Load() {
			stopped <- errors.New("Stop returned before the reader finished")
			return
		}
		stopped <- err
	}()

	// Long enough that a Stop which did not wait would have returned by now.
	time.Sleep(50 * time.Millisecond)
	exited.Store(true)
	h.releaseLoops()

	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(settleWait):
		t.Fatal("Stop did not return after the reader finished")
	}
}

// Every Stop waits on the one live cycle — the one it took, or the one another
// Stop took. A client's recovery and reconnect paths call Stop on their own
// goroutines, and a Stop that returned early would let its caller start a second
// cycle over the top of the first. retire is the owner's last act on the cycle,
// so no Stop may return before it has run.
func TestDrainGateRetireRunsOnceOnTheOwner(t *testing.T) {
	h := newGateHarness(t, `test receiver "two stops"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	var retires atomic.Int32
	var retired atomic.Bool
	retire := func(bool) {
		retires.Add(1)
		retired.Store(true)
	}

	const stoppers = 2
	seen := make([]bool, stoppers)
	errs := make([]error, stoppers)
	var wg sync.WaitGroup
	for i := 0; i < stoppers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = h.gate.Stop(retire)
			seen[i] = retired.Load()
		}(i)
	}
	wg.Wait()

	assert.Equal(t, int32(1), retires.Load(), "retire belongs to the Stop that owned the cycle")
	for i := 0; i < stoppers; i++ {
		assert.NoError(t, errs[i], "stopper %d", i)
		assert.True(t, seen[i], "stopper %d returned before the cycle had been retired", i)
	}
}

// A drain that finds the cycle already taken by a Stop waits for it rather than
// reporting it gone — and when its own deadline passes, the Stop it was waiting
// behind gives up with it. Otherwise the drain's bound would be a bound on
// nothing: the Stop would go on waiting for the same stuck delivery.
func TestDrainGateDrainAndStopGiveUpTogether(t *testing.T) {
	h := newGateHarness(t, `test receiver "taken elsewhere"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	// A Stop from a recovery path, already waiting for the delivery when the
	// shutdown's drain arrives.
	stopped := make(chan error, 1)
	go func() { stopped <- h.gate.Stop(nil) }()

	// Let it take the cycle before the drain looks for it.
	require.Eventually(t, func() bool {
		return h.gate.stillRunning()
	}, settleWait, time.Millisecond, "the Stop should have taken charge of the cycle")

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()

	var drainErr error
	returnsWithin(t, settleWait, "Drain behind a waiting Stop", func() {
		drainErr = h.gate.Drain(ctx, nil)
	})
	require.Error(t, drainErr)
	assert.True(t, errors.Is(drainErr, context.DeadlineExceeded), "got %v", drainErr)

	select {
	case err := <-stopped:
		assert.ErrorIs(t, err, ErrStillDelivering, "the Stop should have given up with the drain")
	case <-time.After(settleWait):
		t.Fatal("the waiting Stop outlasted the drain's deadline")
	}

	// And a drain arriving later is told the condition rather than given a
	// second, unbounded chance at the same delivery.
	assert.ErrorIs(t, h.gate.Drain(context.Background(), nil), ErrStillDelivering)
}

// The other half of that, and the ordinary case rather than the stuck one: a
// Drain that finds the cycle already taken by a Stop waits for the delivery and
// reports a clean drain when it finishes inside the budget.
//
// A drain is a promise that what the broker had already sent has been handled,
// and the promise has to hold whoever happens to be holding the cycle. Reporting
// the delivery gone because another waiter got there first would be a drain that
// says nothing was in flight while something was.
func TestDrainGateDrainBehindAStopIsCleanWhenTheDeliveryFinishes(t *testing.T) {
	h := newGateHarness(t, `test receiver "patient behind a stop"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	// A Stop from a recovery path, waiting for the delivery when the shutdown's
	// drain arrives.
	stopped := make(chan error, 1)
	go func() { stopped <- h.gate.Stop(nil) }()
	require.Eventually(t, func() bool {
		return h.gate.stillRunning()
	}, settleWait, time.Millisecond, "the Stop should have taken charge of the cycle")

	// Released only once the drain is committed to waiting. Drain records the
	// gate as drained before it goes looking for the cycle, so that flag is the
	// barrier — and from there the only way past the wait is the delivery
	// finishing, which cannot happen until the release below. Releasing first
	// instead lets the drain find the delivery already done and take the fast
	// path, which is the arm that was already covered: the test then passes
	// whatever the waiting arm does.
	drainErr := make(chan error, 1)
	go func() { drainErr <- h.gate.Drain(context.Background(), nil) }()
	require.Eventually(t, h.gate.Drained, settleWait, time.Millisecond,
		"the drain never got as far as looking for the cycle")
	h.releaseLoops()

	select {
	case err := <-drainErr:
		assert.NoError(t, err, "a drain whose delivery finished inside the budget is clean")
	case <-time.After(settleWait):
		t.Fatal("the drain never noticed the delivery it was waiting on finish")
	}
	assert.NoError(t, <-stopped)
}

// A Stop gives up the cycle before it waits for the readers, so that a stuck
// delivery cannot keep another Stop waiting indefinitely. A Start landing in
// that window must be refused: a client's recovery and reconnect paths run on
// their own goroutines, so the one that starts is not the one that stopped, and
// two cycles consuming at once leaves the next drain answering for whichever of
// them it happened to take.
func TestDrainGateStartIsRefusedWhileStopping(t *testing.T) {
	h := newGateHarness(t, `test receiver "stopping"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	// A Stop on a recovery goroutine, waiting for a delivery that does not
	// finish. No drain, so it waits indefinitely — which is its contract.
	stopped := make(chan error, 1)
	go func() { stopped <- h.gate.Stop(nil) }()
	require.Eventually(t, func() bool { return h.gate.stillRunning() }, settleWait, time.Millisecond,
		"the Stop should have taken charge of the cycle")

	err := h.start(1)
	require.Error(t, err, "a second cycle must not be installed over a live one")
	assert.ErrorIs(t, err, ErrStopping)
	assert.NotErrorIs(t, err, ErrDrained, "nothing was drained, so the refusal is the transient one")

	// Transient, as the error says: once the Stop is done, starting again works.
	h.releaseLoops()
	require.NoError(t, <-stopped)
	h.waitExited(1)

	h.obeyRead = true
	assert.NoError(t, h.start(1))
}

// A Stop that found the cycle taken reports a delivery still running. Nothing
// else does: the owner reports its own abandonment, and this is the answer for
// everyone who arrives afterwards.
func TestDrainGateASecondStopReportsTheDeliveryToo(t *testing.T) {
	h := newGateHarness(t, `test receiver "second stop"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	require.Error(t, h.gate.Drain(ctx, nil))

	// The owner, which gives up with the drain.
	require.ErrorIs(t, h.gate.Stop(nil), ErrStillDelivering)

	// And a Stop after it, with no cycle left to take and the delivery still
	// going.
	assert.ErrorIs(t, h.gate.Stop(nil), ErrStillDelivering)

	// Once the delivery finishes, that answer changes, because it is asked.
	h.releaseLoops()
	h.waitExited(1)
	h.waitQuiet()
	assert.NoError(t, h.gate.Stop(nil))
}

// retire is the owner's last act on the cycle, and no Stop may return beside
// it — including after a drain has given up, which is the case where the
// owner's own wait is cut short. A caller released early would tear down the
// connection the retire is still using.
func TestDrainGateRetirePrecedesEveryStopEvenAfterGivingUp(t *testing.T) {
	for i := 0; i < 50; i++ {
		h := newGateHarness(t, `test receiver "retire after giving up"`)
		require.NoError(t, h.start(1))
		h.waitEntered(1)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		require.Error(t, h.gate.Drain(ctx, nil), "iteration %d", i)
		cancel()

		var retired atomic.Bool
		retire := func(bool) {
			// Long enough that a Stop released beside this one, rather than
			// behind it, loses the race it must not be in.
			time.Sleep(time.Millisecond)
			retired.Store(true)
		}

		const stoppers = 3
		seen := make([]bool, stoppers)
		var wg sync.WaitGroup
		for j := 0; j < stoppers; j++ {
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				h.gate.Stop(retire)
				seen[j] = retired.Load()
			}(j)
		}
		wg.Wait()

		for j := 0; j < stoppers; j++ {
			require.True(t, seen[j], "iteration %d: stopper %d returned before the cycle had been retired", i, j)
		}
	}
}

// Every waiter gives up with the drain that gave up — the owning drain included,
// which is the one that would otherwise wait forever, since it is the one a
// caller may have handed no deadline at all.
func TestDrainGateTheOwningDrainGivesUpToo(t *testing.T) {
	h := newGateHarness(t, `test receiver "unbounded drain"`)

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	// The owning drain, with no deadline of its own: it took the cycle, so it
	// is the one waiting on the reader.
	owner := make(chan error, 1)
	go func() { owner <- h.gate.Drain(context.Background(), nil) }()

	require.Eventually(t, func() bool { return h.gate.stillRunning() }, settleWait, time.Millisecond,
		"the drain should have taken charge of the cycle")

	// A second drain, bounded, which finds the cycle taken and gives up on it.
	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	require.Error(t, h.gate.Drain(ctx, nil))

	select {
	case err := <-owner:
		assert.ErrorIs(t, err, ErrStillDelivering, "the owning drain should have given up with the other")
	case <-time.After(settleWait):
		t.Fatal("the owning drain outlasted the deadline that gave up on its reader")
	}
}

// Draining is terminal wherever anything can restart a receiver. A client's
// reconnect and recovery paths both end in Start and stay live until the
// connection is closed, so anything short of a permanent refusal leaves a window
// in which one of them puts the receiver back to consuming — during the phase
// that waits for it to have stopped.
func TestDrainGateDrainIsTerminal(t *testing.T) {
	t.Run("drained before it was ever started", func(t *testing.T) {
		h := newGateHarness(t, `test receiver "never started"`)
		require.NoError(t, h.gate.Drain(t.Context(), nil), "there was nothing to drain")
		assert.ErrorIs(t, h.start(1), ErrDrained)
	})

	t.Run("drained while started", func(t *testing.T) {
		h := newGateHarness(t, `test receiver "started"`)
		h.obeyRead = true
		require.NoError(t, h.start(1))
		h.waitEntered(1)
		require.NoError(t, h.gate.Drain(t.Context(), nil))
		h.waitExited(1)
		assert.ErrorIs(t, h.start(1), ErrDrained)
	})

	t.Run("after a stop, which is what a recovery path would retry", func(t *testing.T) {
		h := newGateHarness(t, `test receiver "stopped"`)
		h.obeyRead = true
		require.NoError(t, h.start(1))
		h.waitEntered(1)
		require.NoError(t, h.gate.Drain(t.Context(), nil))
		require.NoError(t, h.gate.Stop(nil))
		assert.ErrorIs(t, h.start(1), ErrDrained)
	})

	t.Run("a second start without a stop is the other refusal", func(t *testing.T) {
		h := newGateHarness(t, `test receiver "twice"`)
		h.obeyRead = true
		require.NoError(t, h.start(1))
		h.waitEntered(1)
		assert.ErrorIs(t, h.start(1), ErrAlreadyStarted)
	})
}

// The readers are counted before any of them is spawned, and the cycle is
// finished only when the last has returned. A count raised after the fact has a
// window in which a drain finds zero, returns at once, and reports a clean drain
// of a loop that had not started.
func TestDrainGateWaitsForEveryReader(t *testing.T) {
	h := newGateHarness(t, `test receiver "three pollers"`)

	require.NoError(t, h.start(3))
	h.waitEntered(3)

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	assert.Error(t, h.gate.Drain(ctx, nil), "three readers are still going")

	h.releaseLoops()
	h.waitExited(3)
	h.waitQuiet()

	// Asked again, so the answer moves with the readers.
	assert.NoError(t, h.gate.Drain(context.Background(), nil))
	assert.NoError(t, h.gate.Stop(nil))
}

// A cycle with no readers has a done channel nothing will ever close, so every
// drain would burn its whole deadline and every stop would report a delivery
// still running — a configuration error that presents as a hung shutdown.
func TestDrainGateRefusesACycleWithNoReaders(t *testing.T) {
	h := newGateHarness(t, `test receiver "no readers"`)

	id, err := h.gate.Start(context.Background(), 0, h.loop)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at least 1")
	assert.False(t, id.Valid(), "a refused start names no cycle")

	id, err = h.gate.Start(context.Background(), 1, nil)
	require.Error(t, err)
	assert.False(t, id.Valid(), "a refused start names no cycle")

	// Refused, so nothing was installed: a start that can succeed still can.
	h.obeyRead = true
	assert.NoError(t, h.start(1))
}

// The two contexts are two different lifetimes, and which one a delivery rides
// is the whole reason there are two. Cancelling reading must not cancel the work
// it was ending, nor the acknowledgement that work was about to produce.
func TestDrainGateWorkOutlivesReading(t *testing.T) {
	h := newGateHarness(t, `test receiver "two contexts"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	h.waitEntered(1)
	readCtx, workCtx := h.contexts()
	require.NotNil(t, readCtx)
	require.NotNil(t, workCtx)

	require.NoError(t, h.gate.Drain(t.Context(), nil))
	h.waitExited(1)

	assert.Error(t, readCtx.Err(), "a drain stops reading")
	assert.NoError(t, workCtx.Err(), "a drain settles nothing and cancels no work")

	require.NoError(t, h.gate.Stop(nil))
	assert.Error(t, workCtx.Err(), "a stop ends the work and the settles with it")
}

// Reading is cancelled in some places and deliberately not in others, and two of
// the three are silent. A receiver that withdrew its consumer at the source is
// finishing the deliveries the broker had already sent; cancelling it is how
// that backlog gets redelivered instead, which is the outcome the withdrawal
// existed to avoid.
func TestDrainGateDoesNotCancelAWithdrawnReader(t *testing.T) {
	t.Run("not while the reader is finishing its backlog", func(t *testing.T) {
		h := newGateHarness(t, `test receiver "backlog"`)
		// Deliberately not obeyRead: this reader leaves when its backlog is
		// done, the way one does whose broker closed the delivery stream
		// behind what it had already sent.
		require.NoError(t, h.start(1))
		h.waitEntered(1)

		// The hook reports the withdrawal, and says so, so the backlog is
		// released at a known point in the drain rather than after a sleep
		// chosen to be long enough.
		withdrawn := make(chan struct{})
		drained := make(chan error, 1)
		go func() {
			drained <- h.gate.Drain(context.Background(), func(context.Context) bool {
				close(withdrawn)
				return true
			})
		}()

		<-withdrawn
		h.releaseLoops()

		select {
		case err := <-drained:
			require.NoError(t, err)
		case <-time.After(settleWait):
			t.Fatal("Drain did not return once the reader had finished")
		}

		readErr, saw := h.readErrAsLoopExited()
		require.True(t, saw)
		assert.NoError(t, readErr, "the gate cancelled reading out from under a reader that was still finishing")
	})

	t.Run("not on the timeout path either", func(t *testing.T) {
		h := newGateHarness(t, `test receiver "withdrawn"`)
		require.NoError(t, h.start(1))
		h.waitEntered(1)

		ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
		defer cancel()
		require.Error(t, h.gate.Drain(ctx, func(context.Context) bool { return true }))

		readCtx, _ := h.contexts()
		assert.NoError(t, readCtx.Err(),
			"a drain that timed out on a withdrawn reader should leave it finishing what the broker already sent")
	})

	t.Run("but a fallback cancel does", func(t *testing.T) {
		h := newGateHarness(t, `test receiver "cancelled"`)
		require.NoError(t, h.start(1))
		h.waitEntered(1)

		ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
		defer cancel()
		require.Error(t, h.gate.Drain(ctx, func(context.Context) bool { return false }))

		readCtx, _ := h.contexts()
		assert.Error(t, readCtx.Err(), "a hook that could not stop reading leaves the gate to do it")
	})
}

// A request to a broker to stop sending has no reason to outlive the Stop that
// overtook it: the connection it was protecting is about to go, and a round trip
// that ends only when that connection closes is one more thing a shutdown waits
// for.
func TestDrainGateStopEndsALiveStopReader(t *testing.T) {
	h := newGateHarness(t, `test receiver "overtaken"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	entered := make(chan struct{})
	var hookErr error
	stopReading := func(ctx context.Context) bool {
		close(entered)
		<-ctx.Done()
		hookErr = ctx.Err()
		return false
	}

	drained := make(chan error, 1)
	// A budget far longer than this test: only the Stop can end the hook.
	go func() { drained <- h.gate.Drain(context.Background(), stopReading) }()
	<-entered

	var stopErr error
	returnsWithin(t, settleWait, "Stop while a stop-reader is in flight", func() {
		stopErr = h.gate.Stop(nil)
	})
	assert.NoError(t, stopErr)

	select {
	case <-drained:
	case <-time.After(settleWait):
		t.Fatal("Drain did not return after its hook was cancelled")
	}
	assert.Error(t, hookErr, "the hook should have been told to give up")
}

// Handing out a settler is what makes a delivery unsettled, and the count comes
// back down wherever the protocol says the delivery has left this receiver's
// books.
func TestDrainGateTracksWhatIsStillOwed(t *testing.T) {
	g := NewDrainGate(`test receiver "counting"`)
	assert.Zero(t, g.Unsettled())

	acked, _ := g.Track(&fakeOps{})
	nacked, _ := g.Track(&fakeOps{})
	_, abandon := g.Track(&fakeOps{})
	assert.Equal(t, 3, g.Unsettled())

	settled, err := acked.Ack(t.Context())
	require.NoError(t, err)
	assert.True(t, settled)
	assert.Equal(t, 2, g.Unsettled())

	settled, err = nacked.Nack(t.Context(), "no")
	require.NoError(t, err)
	assert.True(t, settled)
	assert.Equal(t, 1, g.Unsettled())

	// The one path that reaches no settle at all.
	abandon()
	assert.Zero(t, g.Unsettled())
}

// A failed settle still releases the delivery. One whose acknowledgement did not
// reach the broker is genuinely still unsettled, but the count exists to tell a
// shutdown when to stop waiting, and waiting longer for a broker that is
// refusing acknowledgements does not produce a settle.
func TestDrainGateReleasesAFailedSettle(t *testing.T) {
	g := NewDrainGate(`test receiver "refusing broker"`)

	s, _ := g.Track(&fakeOps{ackErr: errors.New("XACK failed")})
	settled, err := s.Ack(t.Context())
	require.Error(t, err)
	assert.False(t, settled)
	assert.Zero(t, g.Unsettled())

	s, _ = g.Track(&fakeOps{nackErr: errors.New("publish to the dead-letter topic failed")})
	settled, err = s.Nack(t.Context(), "why")
	require.Error(t, err)
	assert.False(t, settled)
	assert.Zero(t, g.Unsettled())
}

// A token that has gone is where the delivery stops being this receiver's to
// settle, so it is where the count lets go of it. The settler asks before every
// settle and every keepalive and abandons the delivery when the answer is no,
// never reaching Ack or Nack — so without releasing here the count would hold
// the delivery forever, and every later shutdown would spend its whole budget
// waiting for an acknowledgement that cannot be sent.
func TestDrainGateReleasesAStaleDelivery(t *testing.T) {
	t.Run("on a settle", func(t *testing.T) {
		g := NewDrainGate(`test receiver "stale"`)
		s, _ := g.Track(&fakeOps{invalidReason: "visibility timeout expired"})
		require.Equal(t, 1, g.Unsettled())

		_, err := s.Ack(t.Context())
		require.True(t, IsStale(err))
		assert.Zero(t, g.Unsettled())
	})

	t.Run("on a keepalive, before any settle was attempted", func(t *testing.T) {
		g := NewDrainGate(`test receiver "stale keepalive"`)
		s, _ := g.Track(&fakeOps{invalidReason: "channel reconnected"})

		_, err := s.Keepalive(t.Context())
		require.True(t, IsStale(err))
		assert.Zero(t, g.Unsettled())
	})

	t.Run("a live keepalive releases nothing", func(t *testing.T) {
		g := NewDrainGate(`test receiver "live keepalive"`)
		s, _ := g.Track(&fakeOps{keepaliveOK: true})

		extended, err := s.Keepalive(t.Context())
		require.NoError(t, err)
		assert.True(t, extended)
		assert.Equal(t, 1, g.Unsettled(), "extending a lease is the opposite of being finished with a delivery")
	})
}

// The release is guarded, because a guard against a second call is invisible to
// any test that makes the first call. Each of these reaches the release twice
// for one delivery, and the count may not go below zero — a count one too low is
// a shutdown that stops waiting with work still outstanding.
func TestDrainGateReleaseIsGuarded(t *testing.T) {
	t.Run("a failed settle retried", func(t *testing.T) {
		// The settler releases its claim when an op fails, so a retry reaches
		// Ack a second time — and with it, the release. This is the path that
		// was missed three times in review, in all four receivers.
		ops := &fakeOps{ackErr: errors.New("XACK failed")}
		g := NewDrainGate(`test receiver "retry"`)
		s, _ := g.Track(ops)

		_, err := s.Ack(t.Context())
		require.Error(t, err)

		ops.mu.Lock()
		ops.ackErr = nil
		ops.mu.Unlock()

		settled, err := s.Ack(t.Context())
		require.NoError(t, err)
		assert.True(t, settled)

		acks, _, _ := ops.counts()
		assert.Equal(t, 2, acks, "the retry should have reached the broker")
		assert.Zero(t, g.Unsettled(), "and the delivery should have been released once, not twice")
	})

	t.Run("a stale token asked twice", func(t *testing.T) {
		// A keepalive that finds the token stale, then a settle that finds the
		// same: two releases for one delivery.
		g := NewDrainGate(`test receiver "asked twice"`)
		s, _ := g.Track(&fakeOps{invalidReason: "entry reclaimed"})

		_, err := s.Keepalive(t.Context())
		require.True(t, IsStale(err))
		_, err = s.Nack(t.Context(), "gone")
		require.True(t, IsStale(err))

		assert.Zero(t, g.Unsettled())
	})

	t.Run("abandon twice", func(t *testing.T) {
		g := NewDrainGate(`test receiver "abandoned twice"`)
		_, abandon := g.Track(&fakeOps{})

		abandon()
		abandon()
		assert.Zero(t, g.Unsettled())
	})

	t.Run("abandon after a settle", func(t *testing.T) {
		g := NewDrainGate(`test receiver "both"`)
		s, abandon := g.Track(&fakeOps{})

		_, err := s.Ack(t.Context())
		require.NoError(t, err)
		abandon()
		assert.Zero(t, g.Unsettled())
	})

	t.Run("concurrent settles of the same delivery", func(t *testing.T) {
		g := NewDrainGate(`test receiver "concurrent settles"`)
		s, abandon := g.Track(&fakeOps{})

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.Ack(context.Background())
				s.Nack(context.Background(), "whichever")
				abandon()
			}()
		}
		wg.Wait()
		assert.Zero(t, g.Unsettled())
	})
}

// Track passes its options through, since the mode a receiver chose for a
// delivery is read at every settle point downstream.
func TestDrainGateTrackPassesOptionsThrough(t *testing.T) {
	g := NewDrainGate(`test receiver "auto"`)

	s, _ := g.Track(&fakeOps{})
	assert.False(t, s.Auto())

	s, _ = g.Track(&fakeOps{}, AutoSettle())
	assert.True(t, s.Auto(), "a framework-settled delivery should say so wherever it is handled")

	rec := &failureRecorder{}
	s, _ = g.Track(&fakeOps{ackErr: errors.New("nope")}, OnSettleFailure(rec.hook))
	_, err := s.Ack(t.Context())
	require.Error(t, err)
	assert.Len(t, rec.got(), 1, "the receiver's failure hook should still see its own settles fail")
}

// Every error names the receiver it came from, because a teardown logs them
// against a component and an operator reads them without one.
func TestDrainGateErrorsNameTheReceiver(t *testing.T) {
	g := NewDrainGate(`rabbitmq receiver "orders"`)
	require.NoError(t, g.Drain(context.Background(), nil))

	_, err := g.Start(context.Background(), 1, func(context.Context, context.Context) {})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `rabbitmq receiver "orders"`)
	assert.ErrorIs(t, err, ErrDrained)

	// A gate with no name is still usable, and says only what happened.
	anonymous := NewDrainGate("")
	require.NoError(t, anonymous.Drain(context.Background(), nil))
	_, err = anonymous.Start(context.Background(), 1, func(context.Context, context.Context) {})
	assert.Equal(t, ErrDrained, err)
}

// StartRefusal answers with whatever Start would answer, so that a receiver can
// decline before it registers with its broker rather than after — and tell the
// transient refusal from the permanent one, which is the whole reason it returns
// an error rather than a bool.
func TestDrainGateStartRefusalAnswersAsStartWould(t *testing.T) {
	h := newGateHarness(t, `test receiver "asked first"`)

	assert.NoError(t, h.gate.StartRefusal(), "nothing has started, so a Start would install a cycle")

	require.NoError(t, h.start(1))
	h.waitEntered(1)
	assert.ErrorIs(t, h.gate.StartRefusal(), ErrAlreadyStarted)

	// While a Stop holds the cycle the refusal is the transient one, which a
	// caller waits out rather than treating as a failure.
	stopped := make(chan error, 1)
	go func() { stopped <- h.gate.Stop(nil) }()
	require.Eventually(t, func() bool {
		return errors.Is(h.gate.StartRefusal(), ErrStopping)
	}, settleWait, time.Millisecond, "a Start refused by a Stop in progress should be transient")

	h.releaseLoops()
	require.NoError(t, <-stopped)
	assert.NoError(t, h.gate.StartRefusal(), "the Stop has finished with the cycle")

	// And after a drain it is the permanent one, for a gate that never started.
	fresh := NewDrainGate("")
	require.NoError(t, fresh.Drain(context.Background(), nil))
	assert.ErrorIs(t, fresh.StartRefusal(), ErrDrained)
}

// --- Cycle identity -------------------------------------------------------
//
// A gate is stopped by whichever path is undoing its own work, and in a client
// those are several: a connect cleaning up a later failure, a channel recovery
// finding its connection replaced, a reconnect replacing everything. Stop takes
// whatever cycle is installed, so one of them can end a cycle another has just
// installed — and a receiver with no reader and a live consumer registration is
// a queue that is silently not consumed, with a healthy channel and so nothing
// to restart it. These pin the scoped alternative.

// The interleaving from vinculum-rabbitmq#27, as the gate sees it: a cycle is
// taken and retired by another path, a newer one is installed, and the first
// cycle's owner then tries to roll back.
func TestStopCycleLeavesANewerCycleAlone(t *testing.T) {
	h := newGateHarness(t, `test receiver "rolled back"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	first := h.cycleID()
	h.waitEntered(1)

	// Another path takes the cycle and finishes with it, exactly as the
	// reconnect's setup does before it starts its own.
	require.NoError(t, h.gate.Stop(nil))
	h.waitExited(1)

	require.NoError(t, h.start(1))
	second := h.cycleID()
	h.waitEntered(1)
	require.NotEqual(t, first, second, "a second Start installs a cycle of its own")

	var retires atomic.Int64
	require.NoError(t, h.gate.StopCycle(first, func(bool) { retires.Add(1) }),
		"the named cycle's readers had finished, so its rollback has nothing to report")

	assert.Zero(t, retires.Load(), "retire belongs to the cycle that was stopped, and this one was not")
	assert.ErrorIs(t, h.gate.StartRefusal(), ErrAlreadyStarted,
		"the newer cycle must still be installed")
	readCtx, _ := h.contexts()
	assert.NoError(t, readCtx.Err(), "the newer cycle must still be reading")

	// And the newer cycle's own owner can still end it.
	require.NoError(t, h.gate.StopCycle(second, func(bool) { retires.Add(1) }))
	assert.Equal(t, int64(1), retires.Load(), "the owner's retire runs")
	h.waitExited(1)
}

// A rollback's next act is on the resources its loop was reading from — closing
// the channel the deliveries arrived on. So a StopCycle whose cycle another Stop
// is still finishing with waits for that Stop, retire included, rather than
// returning to a caller that would pull the channel out from under a live loop.
func TestStopCycleWaitsForAStopThatTookItsCycle(t *testing.T) {
	h := newGateHarness(t, `test receiver "taken elsewhere"`)

	require.NoError(t, h.start(1))
	id := h.cycleID()
	h.waitEntered(1)

	// The owner blocks: the reader is inside a delivery that only release ends.
	var retired atomic.Bool
	owned := make(chan error, 1)
	go func() { owned <- h.gate.Stop(func(bool) { retired.Store(true) }) }()
	require.Eventually(t, func() bool {
		return errors.Is(h.gate.StartRefusal(), ErrStopping)
	}, settleWait, time.Millisecond, "the Stop should have taken the cycle")

	scoped := make(chan error, 1)
	go func() { scoped <- h.gate.StopCycle(id, nil) }()

	select {
	case err := <-scoped:
		t.Fatalf("StopCycle returned while the owner was still finishing with the cycle: %v", err)
	case <-time.After(10 * time.Millisecond):
	}

	h.releaseLoops()
	require.NoError(t, <-owned)

	select {
	case err := <-scoped:
		require.NoError(t, err, "the readers finished, so there is nothing to report")
		assert.True(t, retired.Load(), "the owner's retire must have run before this returned")
	case <-time.After(settleWait):
		t.Fatal("StopCycle did not return once the owner had finished")
	}
}

// Where it does own the cycle, it is Stop: same wait, same retire, same verdict
// on a delivery a drain already gave up on.
func TestStopCycleIsStopWhenItOwnsTheCycle(t *testing.T) {
	h := newGateHarness(t, `test receiver "owned"`)

	require.NoError(t, h.start(1))
	id := h.cycleID()
	h.waitEntered(1)

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	require.Error(t, h.gate.Drain(ctx, nil))

	var abandoned bool
	var err error
	returnsWithin(t, settleWait, "StopCycle after a drain that gave up", func() {
		err = h.gate.StopCycle(id, func(a bool) { abandoned = a })
	})

	assert.ErrorIs(t, err, ErrStillDelivering)
	assert.True(t, abandoned, "retire should be told the delivery was still running")
}

// A zero CycleID is refused rather than read as "whatever is current". A caller
// holding one either never captured the id or has already given the cycle up,
// and both are the mistake a scoped stop exists to prevent — so the quiet
// no-op is as wrong as the untied stop.
func TestStopCycleRefusesAZeroCycleID(t *testing.T) {
	h := newGateHarness(t, `test receiver "no id"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	h.waitEntered(1)

	var retires atomic.Int64
	err := h.gate.StopCycle(CycleID{}, func(bool) { retires.Add(1) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zero CycleID")
	assert.Contains(t, err.Error(), `test receiver "no id"`, "the error names the receiver, as every other does")

	assert.Zero(t, retires.Load())
	assert.ErrorIs(t, h.gate.StartRefusal(), ErrAlreadyStarted, "nothing was stopped")
	readCtx, _ := h.contexts()
	assert.NoError(t, readCtx.Err(), "nothing was stopped")

	assert.False(t, CycleID{}.Valid())
	assert.True(t, h.cycleID().Valid())
}

// One wait, and then one decision — AwaitStopped's share of the rule the drain's
// waits state twice. An answer computed inside a select arm is an answer that
// depends on which of two ready channels the runtime happened to pick, and a
// caller waiting out a stop is a connect on a deadline it shares with
// everything else it has to do: told "timeout" for a wait that succeeded, it
// returns to a backoff it had just earned its way out of.
//
// The construction makes nil the only correct answer. The context is cancelled
// *after* the owner's Stop has returned, so retired is closed before ctx is
// ever done, and every waiter — parked in its select, or still between reading
// retiring and reaching it — must report the stop it was waiting for as
// finished. Waiters are many and spawned late so that some are still in that
// prologue when the two events land together.
func TestAwaitStoppedPrefersTheStopItWaitedFor(t *testing.T) {
	const waiters = 256

	for i := 0; i < 20; i++ {
		h := newGateHarness(t, `test receiver "both ready"`)

		require.NoError(t, h.start(1))
		h.waitEntered(1)

		owned := make(chan error, 1)
		go func() { owned <- h.gate.Stop(nil) }()
		require.Eventually(t, func() bool {
			return errors.Is(h.gate.StartRefusal(), ErrStopping)
		}, settleWait, time.Millisecond, "the Stop should have taken the cycle")

		ctx, cancel := context.WithCancel(context.Background())
		errs := make(chan error, waiters)
		for w := 0; w < waiters; w++ {
			go func() { errs <- h.gate.AwaitStopped(ctx) }()
		}

		// retired closes inside the Stop this unblocks; the cancel follows it by
		// microseconds, which is the window.
		h.releaseLoops()
		require.NoError(t, <-owned)
		cancel()

		for w := 0; w < waiters; w++ {
			require.NoError(t, <-errs,
				"iteration %d: the stop had finished before the context was cancelled, so no waiter may call it a timeout", i)
		}
	}
}

// An id from another gate is refused for the reason the zero one is. Cycles are
// distinct across gates, so it would never match the current cycle: it would
// fall through to the stale-id answer, which would be read off the other
// receiver's cycle and reported under this one's name.
func TestStopCycleRefusesAnotherGatesCycleID(t *testing.T) {
	mine := newGateHarness(t, `test receiver "mine"`)
	mine.obeyRead = true
	require.NoError(t, mine.start(1))
	mine.waitEntered(1)

	// The other gate's cycle is deliberately left mid-delivery, so that the
	// answer its id would have produced is one this gate must not give.
	theirs := newGateHarness(t, `test receiver "theirs"`)
	require.NoError(t, theirs.start(1))
	theirs.waitEntered(1)
	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	require.Error(t, theirs.gate.Drain(ctx, nil))

	var retires atomic.Int64
	err := mine.gate.StopCycle(theirs.cycleID(), func(bool) { retires.Add(1) })
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrStillDelivering,
		"the other gate's overrunning delivery must not be answered for here")
	assert.Contains(t, err.Error(), `test receiver "theirs"`, "the error says whose id it is")
	assert.Contains(t, err.Error(), `test receiver "mine"`, "and which gate refused it")

	assert.Zero(t, retires.Load())
	assert.ErrorIs(t, mine.gate.StartRefusal(), ErrAlreadyStarted, "nothing of this gate's was stopped")
	readCtx, _ := mine.contexts()
	assert.NoError(t, readCtx.Err(), "nothing of this gate's was stopped")
}

// ErrStopping's remedy. A Start refused because another goroutine's Stop is
// still finishing is worth retrying, and this is the wait for it: Stop would
// also wait, but a Stop is not a wait — if the refusal clears first it ends
// whatever cycle is current, which is how vinculum-rabbitmq#27 happens.
func TestAwaitStoppedWaitsOutTheRefusalAndStopsNothing(t *testing.T) {
	h := newGateHarness(t, `test receiver "waited out"`)

	assert.NoError(t, h.gate.AwaitStopped(context.Background()),
		"nothing has started, so there is no Stop to wait for")

	require.NoError(t, h.start(1))
	h.waitEntered(1)
	assert.NoError(t, h.gate.AwaitStopped(context.Background()),
		"a live cycle is not a Stop in progress")

	var retired atomic.Bool
	owned := make(chan error, 1)
	go func() { owned <- h.gate.Stop(func(bool) { retired.Store(true) }) }()
	require.Eventually(t, func() bool {
		return errors.Is(h.gate.StartRefusal(), ErrStopping)
	}, settleWait, time.Millisecond, "the Stop should have taken the cycle")

	// Bounded, which Stop-as-a-wait is not: the caller holds a connect's
	// deadline and the delivery here is one nothing can interrupt.
	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	err := h.gate.AwaitStopped(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), `test receiver "waited out"`)

	waited := make(chan error, 1)
	go func() { waited <- h.gate.AwaitStopped(context.Background()) }()
	select {
	case err := <-waited:
		t.Fatalf("AwaitStopped returned while the Stop was still finishing: %v", err)
	case <-time.After(10 * time.Millisecond):
	}

	h.releaseLoops()
	require.NoError(t, <-owned)

	select {
	case err := <-waited:
		require.NoError(t, err)
		assert.True(t, retired.Load(), "the wait is for the owner's retire, not only for its readers")
	case <-time.After(settleWait):
		t.Fatal("AwaitStopped did not return once the Stop had finished")
	}

	// It stopped nothing, so the receiver can be started again.
	h.obeyRead = true
	assert.NoError(t, h.gate.StartRefusal())
	require.NoError(t, h.start(1))
}

// A stop reports on the cycle it was given, not on whichever cycle a Drain or a
// Stop published last. Without the id there is one gate-wide answer, and after a
// restart it belongs to a different cycle than the caller's: a clean rollback
// reported as a stuck delivery, or a stuck one reported clean.
func TestStopCycleReportsOnTheCycleItNamed(t *testing.T) {
	h := newGateHarness(t, `test receiver "two cycles"`)
	h.obeyRead = true

	require.NoError(t, h.start(1))
	first := h.cycleID()
	h.waitEntered(1)
	require.NoError(t, h.gate.Stop(nil))
	h.waitExited(1)
	h.waitQuiet()

	// The second cycle's delivery is one nothing can interrupt. Set after the
	// first reader has gone, so no reader is reading the flag as it changes.
	h.obeyRead = false
	require.NoError(t, h.start(1))
	second := h.cycleID()
	h.waitEntered(1)

	ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
	defer cancel()
	require.Error(t, h.gate.Drain(ctx, nil))
	require.ErrorIs(t, h.gate.StopCycle(second, nil), ErrStillDelivering,
		"the second cycle's own owner is told its delivery overran")

	assert.NoError(t, h.gate.StopCycle(first, nil),
		"the first cycle's readers finished long ago, whatever the second's are doing")
}

// An untied Stop that waited out another Stop reports on the cycle it waited
// for, not on whichever cycle the gate published last. Once the owner has
// finished, a Start and a Drain can install and publish a second cycle before
// the waiter is scheduled, and that cycle's overrunning delivery is not the
// waiter's news.
//
// The same stale report StopCycle avoids by answering from the cycle it named.
// Pre-existing in the untied path, and the id makes the same answer available
// there: the cycle the waiter waited on is the one it should report.
//
// Reachable only by scheduling, so the restart runs on the very goroutine whose
// close(retired) released the waiter: under GOMAXPROCS=1 it still holds the
// processor and reaches its Drain's publish before the waiter wakes. Reverting
// the fix fails every one of these iterations under GOMAXPROCS=1 and about half
// of them at default parallelism, so the window is not a theoretical one.
func TestASecondStopReportsOnTheCycleItWaitedFor(t *testing.T) {
	waited := 0
	for i := 0; i < 20; i++ {
		g := NewDrainGate(`test receiver "stale second stop"`)

		entered := make(chan struct{})
		release := make(chan struct{})
		_, err := g.Start(context.Background(), 1, func(readCtx, workCtx context.Context) {
			close(entered)
			<-release // a delivery no cancellation can interrupt
		})
		require.NoError(t, err)
		<-entered

		// The second cycle's reader, stuck in the same way, so its drain has to
		// give up and the gate is left publishing an overrunning delivery.
		stuck := make(chan struct{})
		second := make(chan struct{})

		// The owner. It takes the cycle, waits out the delivery, and then —
		// still on the goroutine whose close(retired) released the waiter —
		// restarts and drains, which is what puts a newer cycle in
		// stillDelivering while the waiter is on its way to read it.
		owner := make(chan error, 1)
		go func() {
			stopErr := g.Stop(nil)
			if _, err := g.Start(context.Background(), 1, func(readCtx, workCtx context.Context) {
				close(second)
				<-stuck
			}); err != nil {
				owner <- err
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), shortDeadline)
			defer cancel()
			_ = g.Drain(ctx, nil)
			owner <- stopErr
		}()
		require.Eventually(t, func() bool { return errors.Is(g.StartRefusal(), ErrStopping) },
			settleWait, time.Millisecond, "the owner should have taken the cycle")

		// The waiter, behind the owner on that cycle's retired. The sleep gives
		// it time to get there; tookACycle is what makes the test not depend on
		// that, since retire runs only for a Stop that owned a cycle. A waiter
		// slow enough to arrive after the restart owns the *second* cycle, is
		// abandoned by that cycle's drain, and is right to say so — an answer
		// indistinguishable from the bug, so that iteration is not one of these.
		var tookACycle atomic.Bool
		waiter := make(chan error, 1)
		go func() { waiter <- g.Stop(func(bool) { tookACycle.Store(true) }) }()
		time.Sleep(time.Millisecond)

		// Let the first cycle's delivery finish, cleanly. Whatever the second
		// cycle's readers are doing, the waiter's answer is about this one.
		close(release)
		require.NoError(t, <-owner)
		<-second

		waitErr := <-waiter
		if !tookACycle.Load() {
			waited++
			assert.NoError(t, waitErr,
				"the cycle the waiter waited on finished delivering; a later cycle's overrun is not its news")
		}

		// The gaveUp the second cycle's drain closed outranks a finished loop, so
		// let the gate notice the reader before stopping it: this Stop is
		// cleanup, and its answer is not the one under test.
		close(stuck)
		require.Eventually(t, func() bool { return !g.stillRunning() }, settleWait, time.Millisecond,
			"the second cycle's reader should have finished")
		require.NoError(t, g.Stop(nil))
	}

	// The skip above is a checked hole rather than a silent one: if every
	// iteration took a cycle, the assertion ran on none of them.
	require.NotZero(t, waited, "no iteration reached the waiter path")
}

// A stale id stops nothing even while a Start is installing a cycle alongside
// it, which is the ordering the rollback in vinculum-rabbitmq#27 got wrong.
//
// Under -race, and many times, because the two run concurrently in the client:
// the recovery's rollback and the reconnect's setup are separate goroutines.
func TestStopCycleNeverTakesACycleItDidNotInstall(t *testing.T) {
	for i := 0; i < 200; i++ {
		h := newGateHarness(t, `test receiver "raced"`)
		h.obeyRead = true

		require.NoError(t, h.start(1))
		stale := h.cycleID()
		h.waitEntered(1)
		require.NoError(t, h.gate.Stop(nil))
		h.waitExited(1)

		var retires atomic.Int64
		var startErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); startErr = h.start(1) }()
		go func() {
			defer wg.Done()
			_ = h.gate.StopCycle(stale, func(bool) { retires.Add(1) })
		}()
		wg.Wait()

		require.NoError(t, startErr, "the previous Stop had finished, so the Start must succeed")
		require.Zero(t, retires.Load(), "the stale id must never retire the cycle the Start installed")
		require.ErrorIs(t, h.gate.StartRefusal(), ErrAlreadyStarted,
			"the installed cycle must still be installed")

		h.releaseLoops()
		require.NoError(t, h.gate.Stop(nil))
	}
}

// A rollback racing a reconnect — the client's two goroutines, as they actually
// run — never ends the cycle the reconnect installed, whichever of them gets
// there first.
//
// **What this does not prove**, said rather than implied by its presence: that
// the id match and the take are one critical section. Splitting them leaves a
// window between deciding "this cycle is mine" and acting on it, and reaching it
// needs the other goroutine's whole Stop — including its readers' exit — plus
// its Start to land between two adjacent lock acquisitions. The mutation that
// splits them passes this test 500 times over. The single critical section in
// stop() is argued from the code, and widening the window to prove it would
// mean a test-only hook in the gate.
func TestStopCycleRacingAStopAndARestart(t *testing.T) {
	for i := 0; i < 500; i++ {
		h := newGateHarness(t, `test receiver "raced restart"`)
		h.obeyRead = true

		require.NoError(t, h.start(1))
		id := h.cycleID()
		h.waitEntered(1)

		var startErr error
		var wg sync.WaitGroup
		wg.Add(2)
		// The cycle's own owner, rolling back.
		go func() { defer wg.Done(); _ = h.gate.StopCycle(id, nil) }()
		// A reconnect: ends whatever is there and installs its own.
		go func() {
			defer wg.Done()
			_ = h.gate.Stop(nil)
			startErr = h.start(1)
		}()
		wg.Wait()

		if startErr == nil {
			require.ErrorIs(t, h.gate.StartRefusal(), ErrAlreadyStarted,
				"the rollback must not have ended the cycle the reconnect installed")
		}

		h.releaseLoops()
		_ = h.gate.Stop(nil)
	}
}

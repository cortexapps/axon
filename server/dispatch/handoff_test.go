package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"github.com/cortexapps/axon-server/config"
	"github.com/cortexapps/axon-server/metrics"
	"github.com/cortexapps/axon-server/tunnel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// These tests cover dispatch on top of the registry's per-token handoff: a
// waiting dispatch is handed the next free stream in arrival order, learns at
// once when the token's streams are gone, and many concurrent dispatches
// share streams without two calls ever riding one stream. Run with -race.

// finishCall plays the agent answering a held call with an empty 204.
func finishCall(d *Dispatcher, streamID, callID string) {
	d.HandleFrame(streamID, &pb.CallFrame{CallId: callID, Body: &pb.CallFrame_Start{Start: &pb.CallStart{
		PseudoHeaders: map[string]string{":status": "204"},
	}}})
	d.HandleFrame(streamID, &pb.CallFrame{CallId: callID, Body: &pb.CallFrame_End{End: &pb.CallEnd{}}})
}

// dispatchAndDrain runs one dispatch to completion as the HTTP adapter would.
func dispatchAndDrain(ctx context.Context, d *Dispatcher, token broker.Token, path string) error {
	resp, err := d.Dispatch(ctx, token, &Request{
		PseudoHeaders: map[string]string{":method": "GET", ":path": path},
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

// Waiting dispatches get the stream in the order they started waiting.
func TestDispatch_WaitersServedInArrivalOrder(t *testing.T) {
	d, registry, token, fs, _ := newTestDispatcher(t)

	holder := holdStream(t, d, token, fs, "/holder")

	const waiting = 4
	errs := make(chan error, waiting)
	for i := range waiting {
		go func() { errs <- dispatchAndDrain(context.Background(), d, token, fmt.Sprintf("/w%d", i)) }()
		// Make sure this one is queued before the next starts.
		require.Eventually(t, func() bool { return registry.Snapshot(token).Waiters == i+1 },
			2*time.Second, time.Millisecond)
	}

	finishCall(d, "stream-1", holder.CallId)
	for i := range waiting {
		start := fs.next(t)
		require.NotNil(t, start.GetStart())
		assert.Equal(t, fmt.Sprintf("/w%d", i), start.GetStart().PseudoHeaders[":path"])
		fs.next(t) // request End
		finishCall(d, "stream-1", start.CallId)
	}
	for range waiting {
		require.NoError(t, <-errs)
	}

	waits, _ := d.AcquireStats()
	assert.EqualValues(t, waiting, waits)
	assert.Eventually(t, func() bool { return d.InflightCount() == 0 }, time.Second, time.Millisecond)
}

// A dispatch waiting on a token whose last stream closes fails at once as
// no-tunnel, instead of sitting out its deadline.
func TestDispatch_WaiterFailsFastWhenTokenGoes(t *testing.T) {
	d, registry, token, fs, handle := newTestDispatcher(t)
	holdStream(t, d, token, fs, "/holder")

	errC := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := d.Dispatch(ctx, token, &Request{PseudoHeaders: map[string]string{":method": "GET", ":path": "/w"}})
		errC <- err
	}()
	require.Eventually(t, func() bool { return registry.Snapshot(token).Waiters == 1 }, 2*time.Second, time.Millisecond)

	// The tunnel service's close path: unregister, then fail the stream's
	// calls (see Service.cleanupStream for why in that order).
	registry.Unregister(token, handle.StreamID)
	d.HandleStreamClose(handle.StreamID)

	select {
	case err := <-errC:
		dispErr := asDispatchError(t, err)
		assert.Equal(t, FailureNoTunnel, dispErr.Kind)
		assert.ErrorIs(t, err, ErrNoTunnel)
	case <-time.After(2 * time.Second):
		t.Fatal("waiting dispatch did not notice the token's streams were gone")
	}
	assert.Eventually(t, func() bool { return d.InflightCount() == 0 }, time.Second, time.Millisecond)
}

// A waiter that times out leaves the queue, and the stream it might have
// been handed is not lost: the next dispatch still gets it.
func TestDispatch_TimedOutWaiterDoesNotStrandStream(t *testing.T) {
	d, registry, token, fs, handle := newTestDispatcher(t)
	holder := holdStream(t, d, token, fs, "/holder")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := d.Dispatch(ctx, token, &Request{PseudoHeaders: map[string]string{":method": "GET", ":path": "/late"}})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, registry.Snapshot(token).Waiters)

	finishCall(d, "stream-1", holder.CallId)
	require.Eventually(t, func() bool { return !handle.Busy() }, time.Second, time.Millisecond)

	errC := make(chan error, 1)
	go func() { errC <- dispatchAndDrain(context.Background(), d, token, "/next") }()
	start := fs.next(t)
	assert.Equal(t, "/next", start.GetStart().PseudoHeaders[":path"])
	fs.next(t)
	finishCall(d, "stream-1", start.CallId)
	require.NoError(t, <-errC)
}

// autoAgent answers every call on one stream once the request side has
// ended, and flags any CallStart that arrives while another call on the
// same stream is still open -- two calls on one stream at once.
type autoAgent struct {
	d        *Dispatcher
	streamID string
	overlaps *atomic.Int32

	mu   sync.Mutex
	open string // call in flight on this stream, "" when free
}

func (a *autoAgent) send(msg *pb.ServerFrame) error {
	fr := msg.GetCall()
	if fr == nil {
		return nil
	}
	switch fr.Body.(type) {
	case *pb.CallFrame_Start:
		a.mu.Lock()
		if a.open != "" {
			a.overlaps.Add(1)
		}
		a.open = fr.CallId
		a.mu.Unlock()
	case *pb.CallFrame_End:
		go a.respond(fr.CallId)
	}
	return nil
}

func (a *autoAgent) respond(callID string) {
	time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond)
	a.d.HandleFrame(a.streamID, &pb.CallFrame{CallId: callID, Body: &pb.CallFrame_Start{Start: &pb.CallStart{
		PseudoHeaders: map[string]string{":status": "200"},
	}}})
	a.d.HandleFrame(a.streamID, &pb.CallFrame{CallId: callID, Body: &pb.CallFrame_Data{Data: &pb.CallData{
		Payload: []byte("ok:" + callID),
	}}})
	// Free before End: the dispatcher releases the stream while handling
	// End, so clearing after would race the next call's Start.
	a.mu.Lock()
	a.open = ""
	a.mu.Unlock()
	a.d.HandleFrame(a.streamID, &pb.CallFrame{CallId: callID, Body: &pb.CallFrame_End{End: &pb.CallEnd{}}})
}

func newAutoDispatcher(t *testing.T, streams int) (*Dispatcher, *tunnel.ClientRegistry, broker.Token, *atomic.Int32) {
	t.Helper()
	logger := zap.NewNop()
	registry := tunnel.NewClientRegistry(logger)
	d := NewDispatcher(config.Config{MaxFrameBytes: 1024}, registry, metrics.New("test-server"), logger)
	token := broker.NewToken("tok-auto")
	overlaps := new(atomic.Int32)
	for i := range streams {
		a := &autoAgent{d: d, streamID: fmt.Sprintf("auto-%d", i), overlaps: overlaps}
		mustRegister(t, registry, token, tunnel.ClientIdentity{InstanceID: "agent"},
			&tunnel.StreamHandle{StreamID: a.streamID, Send: a.send, Cancel: func() {}})
	}
	return d, registry, token, overlaps
}

// Many callers, few streams: every dispatch completes, no stream ever
// carries two calls, and the dispatcher and registry end empty.
func TestDispatch_ConcurrentStress(t *testing.T) {
	const streams, callers, perCaller = 3, 24, 40
	d, registry, token, overlaps := newAutoDispatcher(t, streams)
	// One deadline for the whole run, so a broken handoff fails the test in
	// seconds rather than once per call.
	testCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()

	var wg sync.WaitGroup
	var failed atomic.Int32
	for c := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perCaller {
				err := dispatchAndDrain(testCtx, d, token, fmt.Sprintf("/c%d/%d", c, i))
				if err != nil {
					failed.Add(1)
					t.Errorf("dispatch failed: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	assert.Zero(t, failed.Load())
	assert.Zero(t, overlaps.Load(), "two calls rode one stream at once")
	assert.Eventually(t, func() bool { return d.InflightCount() == 0 }, 2*time.Second, time.Millisecond)
	assert.Eventually(t, func() bool { return registry.Snapshot(token).Busy == 0 }, 2*time.Second, time.Millisecond)
	assert.Zero(t, registry.Snapshot(token).Waiters)
	waits, _ := d.AcquireStats()
	assert.Positive(t, waits, "with more callers than streams some must have waited")
}

// Callers that give up while queued -- the deadline path -- mixed with
// callers that complete. Nothing is stranded: the queue drains, every
// stream ends idle, and the in-flight count returns to zero.
func TestDispatch_ConcurrentStressWithImpatientCallers(t *testing.T) {
	const streams, callers, perCaller = 2, 24, 30
	d, registry, token, _ := newAutoDispatcher(t, streams)
	testCtx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()

	var wg sync.WaitGroup
	var served, gaveUp atomic.Int32
	for c := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perCaller {
				if testCtx.Err() != nil {
					t.Error("stress run hit its overall deadline")
					return
				}
				ctx, cancel := testCtx, context.CancelFunc(func() {})
				if (c+i)%3 == 0 {
					ctx, cancel = context.WithTimeout(testCtx, time.Duration(rand.IntN(500))*time.Microsecond)
				}
				err := dispatchAndDrain(ctx, d, token, fmt.Sprintf("/c%d/%d", c, i))
				cancel()
				var dispErr *DispatchError
				switch {
				case err == nil:
					served.Add(1)
				case errors.As(err, &dispErr) && dispErr.Kind != FailureNoTunnel:
					gaveUp.Add(1)
				case errors.Is(err, errCallCancelled) || errors.Is(err, io.ErrClosedPipe):
					gaveUp.Add(1)
				default:
					t.Errorf("unexpected dispatch error: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	assert.Positive(t, served.Load())
	assert.Positive(t, gaveUp.Load(), "the short deadlines should have expired some dispatches")
	assert.Eventually(t, func() bool { return d.InflightCount() == 0 }, 5*time.Second, time.Millisecond)
	assert.Eventually(t, func() bool {
		s := registry.Snapshot(token)
		return s.Busy == 0 && s.Waiters == 0
	}, 5*time.Second, time.Millisecond, "a stream or a waiter was stranded")
}

// Calls on different tokens complete while one token is saturated with
// waiters -- the old registry-wide lock let a saturated token's pollers slow
// every other token's dispatch.
func TestDispatch_SaturatedTokenDoesNotBlockOthers(t *testing.T) {
	d, registry, busyToken, fs, _ := newTestDispatcher(t)
	holder := holdStream(t, d, busyToken, fs, "/holder")

	const waiting = 32
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range waiting {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.Dispatch(ctx, busyToken, &Request{PseudoHeaders: map[string]string{":method": "GET", ":path": "/w"}})
		}()
	}
	require.Eventually(t, func() bool { return registry.Snapshot(busyToken).Waiters == waiting }, 2*time.Second, time.Millisecond)

	other := broker.NewToken("tok-other")
	a := &autoAgent{d: d, streamID: "other-1", overlaps: new(atomic.Int32)}
	mustRegister(t, registry, other, tunnel.ClientIdentity{}, &tunnel.StreamHandle{StreamID: a.streamID, Send: a.send, Cancel: func() {}})
	for i := range 20 {
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
		require.NoError(t, dispatchAndDrain(cctx, d, other, fmt.Sprintf("/o%d", i)))
		ccancel()
	}

	cancel()
	wg.Wait()
	assert.Zero(t, registry.Snapshot(busyToken).Waiters)
	finishCall(d, "stream-1", holder.CallId)
}

// When one of a token's streams closes mid-call, its release must not hand
// the dying stream to a waiting dispatch: the waiter belongs on a live
// stream. This is the order Service.cleanupStream uses.
func TestDispatch_ClosingStreamIsNotHandedToWaiter(t *testing.T) {
	d, registry, token, fs, dying := newTestDispatcher(t)
	holdStream(t, d, token, fs, "/holder")

	live := newFakeStream()
	liveHandle := &tunnel.StreamHandle{StreamID: "stream-2", Send: live.send, Cancel: func() {}}
	mustRegister(t, registry, token, tunnel.ClientIdentity{TenantID: "t1"}, liveHandle)
	other := holdStream(t, d, token, live, "/other")

	errC := make(chan error, 1)
	go func() { errC <- dispatchAndDrain(context.Background(), d, token, "/waiter") }()
	require.Eventually(t, func() bool { return registry.Snapshot(token).Waiters == 1 }, 2*time.Second, time.Millisecond)

	registry.Unregister(token, dying.StreamID)
	d.HandleStreamClose(dying.StreamID)

	select {
	case fr := <-fs.notify:
		if fr.GetStart() != nil {
			t.Fatalf("waiter was sent down the closing stream: %v", fr)
		}
	case <-time.After(50 * time.Millisecond):
	}
	assert.Equal(t, 1, registry.Snapshot(token).Waiters, "still waiting for a live stream")

	finishCall(d, "stream-2", other.CallId)
	start := live.next(t)
	require.Equal(t, "/waiter", start.GetStart().PseudoHeaders[":path"])
	live.next(t)
	finishCall(d, "stream-2", start.CallId)
	require.NoError(t, <-errC)
}

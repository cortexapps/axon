package tunnel

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// These tests cover the registry's per-token locking: a stream that comes
// free goes straight to the longest waiting dispatch, nothing waits on a
// timer, and one token's lock never stands in the way of another's.

// recv waits briefly for a waiter's delivery.
func recv(t *testing.T, w *Waiter) *StreamHandle {
	t.Helper()
	select {
	case h := <-w.C():
		return h
	case <-time.After(2 * time.Second):
		t.Fatal("waiter was never served")
		return nil
	}
}

// pending reports whether a waiter has been served yet, without blocking.
func pending(w *Waiter) bool {
	select {
	case h := <-w.C():
		// Put it back so the caller's later receive still sees it.
		w.c <- h
		return false
	default:
		return true
	}
}

func TestAcquire_IdleStreamComesBackWithoutWaiter(t *testing.T) {
	r, token := idleTestRegistry(t)
	registerN(t, r, token, 1)

	h, w := r.Acquire(token)
	require.NotNil(t, h)
	assert.Nil(t, w)
	assert.True(t, h.Busy())
}

func TestAcquire_UnknownTokenReturnsNothing(t *testing.T) {
	r, _ := idleTestRegistry(t)
	h, w := r.Acquire(broker.NewToken("nobody"))
	assert.Nil(t, h)
	assert.Nil(t, w, "no streams at all is not a wait")
}

// A release goes to the waiter, not to the idle stack: the stream never looks
// free to anyone else in between.
func TestRelease_HandsStreamToWaiter(t *testing.T) {
	r, token := idleTestRegistry(t)
	registerN(t, r, token, 1)

	held, _ := r.Acquire(token)
	require.NotNil(t, held)

	h, w := r.Acquire(token)
	require.Nil(t, h)
	require.NotNil(t, w)
	assert.Equal(t, 1, r.Snapshot(token).Waiters)

	held.Release()
	got := recv(t, w)
	assert.Same(t, held, got)
	assert.True(t, got.Busy(), "a handed-off stream stays busy for its new call")
	assert.Equal(t, 0, r.Snapshot(token).Waiters)

	idle, allBusy := r.AcquireIdleStream(token)
	assert.Nil(t, idle, "the stream went to the waiter, so nothing is idle")
	assert.True(t, allBusy)
}

func TestRelease_ServesWaitersInArrivalOrder(t *testing.T) {
	r, token := idleTestRegistry(t)
	registerN(t, r, token, 1)
	held, _ := r.Acquire(token)

	var waiters []*Waiter
	for range 5 {
		_, w := r.Acquire(token)
		require.NotNil(t, w)
		waiters = append(waiters, w)
	}

	cur := held
	for i, w := range waiters {
		for _, later := range waiters[i:] {
			assert.True(t, pending(later), "waiter served out of order")
		}
		cur.Release()
		cur = recv(t, w)
	}
	cur.Release()
	assert.False(t, cur.Busy())
}

// A stream that registers while dispatches are waiting goes to one of them.
func TestRegister_NewStreamServesWaiter(t *testing.T) {
	r, token := idleTestRegistry(t)
	registerN(t, r, token, 1)
	r.Acquire(token)

	_, w := r.Acquire(token)
	require.NotNil(t, w)

	fresh := &StreamHandle{StreamID: "s-new", Send: func(*pb.ServerFrame) error { return nil }, Cancel: func() {}}
	mustRegister(t, r, token, ClientIdentity{TenantID: "t"}, fresh)

	assert.Same(t, fresh, recv(t, w))
	assert.True(t, fresh.Busy())
}

// When the token's last stream goes, waiters learn at once rather than at
// their deadline.
func TestUnregisterLast_WakesWaitersWithNil(t *testing.T) {
	r, token := idleTestRegistry(t)
	handles := registerN(t, r, token, 1)
	r.Acquire(token)

	_, w1 := r.Acquire(token)
	_, w2 := r.Acquire(token)
	require.NotNil(t, w1)
	require.NotNil(t, w2)

	require.True(t, r.Unregister(token, handles[0].StreamID))
	assert.Nil(t, recv(t, w1))
	assert.Nil(t, recv(t, w2))

	h, w := r.Acquire(token)
	assert.Nil(t, h)
	assert.Nil(t, w)
}

// Losing one of several streams leaves the waiters queued for the rest.
func TestUnregisterNotLast_KeepsWaiters(t *testing.T) {
	r, token := idleTestRegistry(t)
	handles := registerN(t, r, token, 2)
	a, _ := r.Acquire(token)
	b, _ := r.Acquire(token)
	_, w := r.Acquire(token)
	require.NotNil(t, w)

	r.Unregister(token, a.StreamID)
	a.Release() // the dead stream's call ends; it must not reach the waiter
	assert.True(t, pending(w))
	assert.False(t, a.Busy())

	b.Release()
	assert.Same(t, b, recv(t, w))
	_ = handles
}

func TestWaiterCancel_BeforeServedWithdraws(t *testing.T) {
	r, token := idleTestRegistry(t)
	registerN(t, r, token, 1)
	held, _ := r.Acquire(token)

	_, w := r.Acquire(token)
	w.Cancel()
	assert.Equal(t, 0, r.Snapshot(token).Waiters)

	held.Release()
	assert.False(t, held.Busy(), "with the waiter gone the stream goes idle")
	h, _ := r.AcquireIdleStream(token)
	assert.Same(t, held, h)
}

// A waiter that gives up just as a stream reaches it must pass the stream on,
// or the stream stays busy forever with no call on it.
func TestWaiterCancel_AfterServedPassesStreamOn(t *testing.T) {
	r, token := idleTestRegistry(t)
	registerN(t, r, token, 1)
	held, _ := r.Acquire(token)

	_, gaveUp := r.Acquire(token)
	_, next := r.Acquire(token)

	held.Release() // reaches gaveUp, which never reads it
	gaveUp.Cancel()

	assert.Same(t, held, recv(t, next), "the abandoned stream went to the next waiter")
	assert.True(t, held.Busy())

	held.Release()
	assert.False(t, held.Busy())
	assert.Equal(t, 0, r.Snapshot(token).Waiters)
}

func TestWaiterCancel_AfterTokenGoneIsHarmless(t *testing.T) {
	r, token := idleTestRegistry(t)
	handles := registerN(t, r, token, 1)
	r.Acquire(token)
	_, w := r.Acquire(token)
	r.Unregister(token, handles[0].StreamID)
	w.Cancel() // nil was delivered; nothing to release
}

// A token that disconnects entirely and comes back gets a fresh entry; the
// old entry's handles must not leak into it.
func TestTokenReconnect_GetsFreshEntry(t *testing.T) {
	r, token := idleTestRegistry(t)
	old := registerN(t, r, token, 1)[0]
	h, _ := r.Acquire(token)
	require.True(t, r.Unregister(token, old.StreamID))

	fresh := &StreamHandle{StreamID: "s-back", Send: func(*pb.ServerFrame) error { return nil }, Cancel: func() {}}
	first, err := r.Register(token, ClientIdentity{TenantID: "t"}, fresh)
	require.NoError(t, err)
	assert.True(t, first, "the reconnect is a new 0->1 edge")

	h.Release() // the old call finishes late
	got, _ := r.AcquireIdleStream(token)
	assert.Same(t, fresh, got)
	again, allBusy := r.AcquireIdleStream(token)
	assert.Nil(t, again, "the old stream must not reappear")
	assert.True(t, allBusy)
	assert.Equal(t, 1, r.Count())
	assert.Equal(t, 1, r.StreamCount())
}

// The point of the change: holding one token's lock does not stop another
// token's dispatch.
func TestTokensDoNotShareALock(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	a, b := broker.NewToken("tok-a"), broker.NewToken("tok-b")
	registerN(t, r, a, 1)
	registerN(t, r, b, 1)

	ea := r.lookup(a.Hashed())
	ea.mu.Lock()
	defer ea.mu.Unlock()

	done := make(chan *StreamHandle)
	go func() {
		h, _ := r.Acquire(b)
		h.Release()
		done <- h
	}()
	select {
	case h := <-done:
		assert.NotNil(t, h)
	case <-time.After(2 * time.Second):
		t.Fatal("token b's acquire blocked on token a's lock")
	}
	assert.Equal(t, 2, r.Count())
	assert.Equal(t, 2, r.StreamCount())
}

// Many dispatches compete for few streams while waiters give up and streams
// come and go. Whatever the interleaving: no stream carries two calls at
// once, every waiter is answered or withdraws, and at the end every stream
// is idle and nobody is queued. Run with -race.
func TestHandoff_ConcurrentStress(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	token := broker.NewToken("tok-stress")

	const (
		baseStreams = 4
		workers     = 32
		rounds      = 200
	)

	var owners sync.Map // *StreamHandle -> *atomic.Int32 (calls on it now)
	track := func(h *StreamHandle) *atomic.Int32 {
		v, _ := owners.LoadOrStore(h, new(atomic.Int32))
		return v.(*atomic.Int32)
	}
	newStream := func(id string) *StreamHandle {
		return &StreamHandle{StreamID: id, Send: func(*pb.ServerFrame) error { return nil }, Cancel: func() {}}
	}
	for i := range baseStreams {
		mustRegister(t, r, token, ClientIdentity{TenantID: "t"}, newStream(fmt.Sprintf("base-%d", i)))
	}

	var overlaps atomic.Int32
	use := func(h *StreamHandle) {
		if track(h).Add(1) != 1 {
			overlaps.Add(1)
		}
		time.Sleep(time.Duration(rand.IntN(200)) * time.Microsecond)
		track(h).Add(-1)
		h.Release()
	}

	stop := make(chan struct{})
	var churn sync.WaitGroup
	churn.Add(1)
	go func() {
		// Extra streams come and go; the base streams keep the token alive.
		defer churn.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id := fmt.Sprintf("churn-%d", i)
			if _, err := r.Register(token, ClientIdentity{TenantID: "t"}, newStream(id)); err == nil {
				time.Sleep(50 * time.Microsecond)
				r.Unregister(token, id)
			}
		}
	}()

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				h, w := r.Acquire(token)
				switch {
				case h != nil:
					use(h)
				case w == nil:
					t.Error("token lost all streams while base streams were registered")
					return
				case rand.IntN(4) == 0:
					// Give up, as a caller hitting its deadline does.
					w.Cancel()
				default:
					select {
					case h := <-w.C():
						if h != nil {
							use(h)
						}
					case <-time.After(5 * time.Second):
						t.Error("waiter starved")
						w.Cancel()
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	churn.Wait()

	assert.Zero(t, overlaps.Load(), "a stream carried two calls at once")
	snap := r.Snapshot(token)
	assert.Equal(t, baseStreams, snap.Streams)
	assert.Zero(t, snap.Busy, "a stream was left busy with no call on it")
	assert.Zero(t, snap.Waiters)
	assert.Equal(t, baseStreams, r.StreamCount())
	assert.Equal(t, 1, r.Count())

	for range baseStreams {
		h, _ := r.AcquireIdleStream(token)
		require.NotNil(t, h, "every base stream must be back on the idle stack")
	}
}

// Tokens connecting and disconnecting concurrently keep the counters exact
// and never resurrect a removed entry. Run with -race.
func TestRegistry_ConcurrentTokenChurn(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	const tokens, cycles, streamsPer = 16, 50, 3

	var wg sync.WaitGroup
	for i := range tokens {
		token := broker.NewToken(fmt.Sprintf("tok-%d", i))
		for s := range streamsPer {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for c := range cycles {
					id := fmt.Sprintf("s-%d-%d", s, c)
					h := &StreamHandle{StreamID: id, Send: func(*pb.ServerFrame) error { return nil }, Cancel: func() {}}
					if _, err := r.Register(token, ClientIdentity{TenantID: "t"}, h); err != nil {
						t.Error(err)
						return
					}
					if got, _ := r.AcquireIdleStream(token); got != nil {
						got.Release()
					}
					r.Snapshot(token)
					r.GetIdentity(token)
					r.Unregister(token, id)
				}
			}()
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range cycles {
			r.ForEach(func(broker.Token, ClientIdentity) {})
			r.Count()
			r.StreamCount()
		}
	}()
	wg.Wait()

	assert.Zero(t, r.Count())
	assert.Zero(t, r.StreamCount())
	n := 0
	r.entries.Range(func(_, _ any) bool { n++; return true })
	assert.Zero(t, n, "a removed entry was left in the map")
}

// The stream cap holds under concurrent opens: per-token locking must still
// make the check and the add one step.
func TestStreamCap_HoldsUnderConcurrentRegister(t *testing.T) {
	r, token := idleTestRegistry(t)
	r.SetMaxStreamsPerToken(5)

	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := &StreamHandle{StreamID: fmt.Sprintf("s-%d", i), Send: func(*pb.ServerFrame) error { return nil }, Cancel: func() {}}
			if _, err := r.Register(token, ClientIdentity{TenantID: "t"}, h); err == nil {
				ok.Add(1)
			} else {
				assert.ErrorIs(t, err, ErrTokenStreamCap)
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 5, ok.Load())
	assert.Equal(t, 5, r.StreamCount())
}

// Exactly one concurrent first stream sees the 0->1 edge.
func TestFirstForToken_ExactlyOnceUnderConcurrency(t *testing.T) {
	for range 20 {
		r, token := idleTestRegistry(t)
		var firsts atomic.Int32
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				h := &StreamHandle{StreamID: fmt.Sprintf("s-%d", i), Send: func(*pb.ServerFrame) error { return nil }, Cancel: func() {}}
				first, err := r.Register(token, ClientIdentity{TenantID: "t"}, h)
				require.NoError(t, err)
				if first {
					firsts.Add(1)
				}
			}()
		}
		wg.Wait()
		require.EqualValues(t, 1, firsts.Load())
	}
}

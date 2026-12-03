package tunnel

import "sync"

// idleStack is one token's stack of streams believed to be idle.
//
// It is a hint, not the truth — each stream's busy flag is: a handle may sit
// here while concurrently acquired elsewhere, so pop confirms with TryAcquire
// and skips losers, and the same handle may briefly appear twice. LIFO is
// deliberate: the most recently released stream is the one most recently
// proven healthy.
//
// It carries its own lock so the dispatch path, which pushes and pops once
// per call, needs only the registry's read lock. Taking the registry's write
// lock there made every dispatch on the server, for every token, queue on one
// mutex alongside stream registration and identity lookups.
type idleStack struct {
	mu    sync.Mutex
	items []*StreamHandle
}

// push returns a stream to the top of the stack.
func (q *idleStack) push(s *StreamHandle) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, s)
}

// pop takes the newest stream that is still registered and can be acquired,
// discarding stale entries on the way. registered reports whether a handle is
// still the live one for its stream ID; it is called with the stack's lock
// held, so it must not call back into the stack.
func (q *idleStack) pop(registered func(*StreamHandle) bool) *StreamHandle {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) > 0 {
		last := len(q.items) - 1
		s := q.items[last]
		// Clear the slot so a stream that has since closed is not kept alive
		// by the backing array.
		q.items[last] = nil
		q.items = q.items[:last]
		if !registered(s) {
			continue // unregistered while queued
		}
		if s.TryAcquire() {
			return s
		}
	}
	return nil
}

// remove drops a stream from the stack by ID. Only the first match goes;
// any duplicate left behind is discarded by pop once the stream is
// unregistered.
func (q *idleStack) remove(streamID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, s := range q.items {
		if s.StreamID == streamID {
			last := len(q.items) - 1
			copy(q.items[i:], q.items[i+1:])
			q.items[last] = nil
			q.items = q.items[:last]
			return
		}
	}
}

// len reports how many entries the stack holds, stale ones included.
func (q *idleStack) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

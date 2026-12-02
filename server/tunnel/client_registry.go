package tunnel

import (
	"container/list"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"go.uber.org/zap"
)

// Locking
//
// The registry has no lock of its own on any per-call path. Tokens are found
// through a concurrent map, and everything about one token -- its streams,
// its idle stack, its waiters -- is guarded by that token's clientEntry.mu.
// Calls on one token therefore never wait on calls for another, which is
// what the single registry-wide mutex this replaces did: every acquire and
// every release on the pod serialized on it, and saturated tokens polling
// for a stream held it while scanning all of their streams.
//
// Lock order: clientEntry.mu is a leaf. Nothing else is acquired while it is
// held -- in particular not a call's lock, and no logging, metrics or sends.

// StreamHandle represents a single tunnel stream to a client.
type StreamHandle struct {
	StreamID string
	// Send sends a ServerFrame to the client through this stream.
	Send func(msg *pb.ServerFrame) error
	// Cancel closes this stream.
	Cancel func()
	// Identity is what the agent that opened this stream claimed in its
	// ClientHello, set at Register. The client entry keeps the first stream's
	// identity, so with several agent replicas on one token it names the
	// wrong agent for every other stream; logs about this stream use this.
	Identity ClientIdentity
	// LastSuccessAt holds the UnixNano timestamp of the most recent successful
	// response received on this stream.
	LastSuccessAt atomic.Int64

	// busy is true while a call is in flight on this stream. Each stream
	// carries at most one call at a time; the dispatcher acquires the stream
	// before sending CallStart and releases it when the call fully
	// terminates. That one-call-per-stream rule is what makes a busy stream
	// genuinely unavailable, which is in turn what gives dispatch its
	// backpressure: an agent that falls behind stops offering idle streams.
	//
	// For a registered stream it only changes under its entry's mu; it is
	// atomic so Busy can be read without that lock.
	busy atomic.Bool

	// entry is the client entry the stream is registered on, set at
	// Register. nil for handles that were never registered.
	entry atomic.Pointer[clientEntry]
}

// Release ends the stream's current call. If a dispatch is waiting for a
// stream on the same token, the stream goes straight to the longest waiting
// one and stays busy; otherwise it returns to the idle stack. Releasing a
// stream that is not busy is a no-op.
//
// A Release must be the only one for its call: once the stream has been
// handed on, a second Release would end the next call's hold on it.
func (s *StreamHandle) Release() {
	if e := s.entry.Load(); e != nil {
		e.release(s)
		return
	}
	s.busy.Store(false)
}

// Busy reports whether a call is currently in flight on this stream.
// Used to relax heartbeat-timeout enforcement while a call is active.
func (s *StreamHandle) Busy() bool {
	return s.busy.Load()
}

// ClientIdentity holds client-supplied identity metadata for a connected
// client. Informational only — it feeds logs, metrics, and BROKER_SERVER
// notifications, never authorization or routing decisions; the broker
// token is the sole credential and dispatch key.
type ClientIdentity struct {
	TenantID      string
	Integration   string
	Alias         string
	InstanceID    string
	ClientVersion string
}

// LogFields renders the client's attribution for a log line.
//
// tokenHash is always present: BROKER_SERVER logs the same hash as its
// connection id, so it is the only field that joins a line here to the
// dispatcher's view of the same token.
//
// The client-supplied fields are omitted when empty rather than written as "",
// so a missing value can be queried as missing. tenant_id matters most: the
// agent sources it solely from CORTEX_TENANT_ID, which is set nowhere outside
// the local test compose files, so it arrives empty in real deployments.
// Emitting "" there would attribute every such line to one non-existent
// tenant and make a blank column indistinguishable from a real empty id.
func (i ClientIdentity) LogFields(token broker.Token) []zap.Field {
	fields := make([]zap.Field, 0, 6)
	fields = append(fields, zap.String("tokenHash", token.Hashed()))
	for _, opt := range []struct{ key, value string }{
		{"tenantId", i.TenantID},
		{"integration", i.Integration},
		{"alias", i.Alias},
		{"instanceId", i.InstanceID},
		{"clientVersion", i.ClientVersion},
	} {
		if opt.value != "" {
			fields = append(fields, zap.String(opt.key, opt.value))
		}
	}
	return fields
}

// clientEntry represents all connections for a single broker token.
type clientEntry struct {
	key   string
	Token broker.Token

	BrokerServerRegistered atomic.Bool

	mu sync.Mutex
	// identity is the first stream's identity; see GetIdentity. Guarded by mu.
	identity ClientIdentity
	streams  map[string]*StreamHandle // streamID -> handle
	// instances counts streams per agent instance ID, so an agent arriving or
	// leaving can be logged once rather than once per stream.
	instances map[string]int
	// idle holds exactly the registered streams that are not busy. LIFO is
	// deliberate: the most recently released stream is the one most recently
	// proven healthy.
	idle []*StreamHandle
	// waiters are dispatches waiting for a stream, oldest first. Elements are
	// *Waiter. A stream that comes free goes to the front one directly.
	waiters list.List
	// dead is set when the last stream leaves and the entry is removed from
	// the registry. A register that finds a dead entry looks the token up
	// again rather than adding to an entry no one can reach.
	dead bool
}

// release is StreamHandle.Release for a registered stream.
func (e *clientEntry) release(s *StreamHandle) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !s.busy.Load() {
		return
	}
	if e.streams[s.StreamID] != s {
		// The stream died mid-call; it is no longer anyone's to hand out.
		s.busy.Store(false)
		return
	}
	e.offerLocked(s)
}

// offerLocked gives a free stream to the longest waiting dispatch, keeping it
// busy, or marks it idle when no one is waiting. Callers hold e.mu.
func (e *clientEntry) offerLocked(s *StreamHandle) {
	if front := e.waiters.Front(); front != nil {
		w := e.waiters.Remove(front).(*Waiter)
		w.elem = nil
		s.busy.Store(true)
		w.c <- s // buffered for exactly this send; never blocks
		return
	}
	s.busy.Store(false)
	e.idle = append(e.idle, s)
}

// popIdleLocked takes the newest idle stream and marks it busy. Callers hold
// e.mu.
func (e *clientEntry) popIdleLocked() *StreamHandle {
	n := len(e.idle)
	if n == 0 {
		return nil
	}
	s := e.idle[n-1]
	e.idle[n-1] = nil
	e.idle = e.idle[:n-1]
	s.busy.Store(true)
	return s
}

// removeIdleLocked drops a stream from the idle stack. Callers hold e.mu.
func (e *clientEntry) removeIdleLocked(s *StreamHandle) {
	if i := slices.Index(e.idle, s); i >= 0 {
		e.idle = slices.Delete(e.idle, i, i+1)
	}
}

// Waiter is a dispatch queued for a stream on a token whose streams were all
// busy. Exactly one value arrives on C: a stream already marked busy for the
// waiter, or nil when the token's last stream on this server went away.
//
// A waiter that stops waiting before receiving from C must call Cancel, so
// a stream handed to it in the meantime is passed on rather than leaked.
type Waiter struct {
	c     chan *StreamHandle
	entry *clientEntry
	// elem is the waiter's place in entry.waiters, nil once served or
	// withdrawn. Guarded by entry.mu.
	elem *list.Element
}

// C delivers the waiter's stream; see Waiter.
func (w *Waiter) C() <-chan *StreamHandle { return w.c }

// Cancel withdraws the waiter. If a stream was handed to it first, Cancel
// releases that stream, which passes it to the next waiter. Call it only
// when not receiving from C.
func (w *Waiter) Cancel() {
	w.entry.mu.Lock()
	if w.elem != nil {
		w.entry.waiters.Remove(w.elem)
		w.elem = nil
		w.entry.mu.Unlock()
		return
	}
	w.entry.mu.Unlock()
	// Served already: the value is in the buffer.
	if s := <-w.c; s != nil {
		s.Release()
	}
}

// ErrTokenStreamCap is returned by Register when the token already holds
// the maximum allowed number of streams.
var ErrTokenStreamCap = errors.New("token is at its stream cap")

// ClientRegistry is a thread-safe registry of connected clients,
// keyed by hashed broker token.
type ClientRegistry struct {
	entries sync.Map // hashed token -> *clientEntry
	logger  *zap.Logger

	// tokens and streams count live entries and streams, for Count and
	// StreamCount, which run on every stream open and close.
	tokens  atomic.Int64
	streams atomic.Int64

	// maxStreamsPerToken caps streams per token; 0 means unlimited.
	maxStreamsPerToken atomic.Int64
}

// NewClientRegistry creates a new client registry.
func NewClientRegistry(logger *zap.Logger) *ClientRegistry {
	return &ClientRegistry{logger: logger}
}

// SetMaxStreamsPerToken sets the per-token stream cap (0 = unlimited).
func (r *ClientRegistry) SetMaxStreamsPerToken(n int) {
	r.maxStreamsPerToken.Store(int64(n))
}

// lookup returns the live entry for a hashed token, or nil.
func (r *ClientRegistry) lookup(key string) *clientEntry {
	v, ok := r.entries.Load(key)
	if !ok {
		return nil
	}
	return v.(*clientEntry)
}

// RegisterResult describes what a Register changed.
type RegisterResult struct {
	// FirstForToken is the token's 0->1 connection edge.
	FirstForToken bool
	// FirstForInstance is the agent instance's 0->1 edge on this server.
	FirstForInstance bool
	// TokenStreams and InstanceStreams are the counts after the register.
	TokenStreams    int
	InstanceStreams int
}

// UnregisterResult describes what an Unregister changed.
type UnregisterResult struct {
	// Found is false when the token or stream was not registered.
	Found bool
	// TokenRemoved is the token's 1->0 edge: the entry was deleted.
	TokenRemoved bool
	// InstanceRemoved is the agent instance's 1->0 edge on this server.
	InstanceRemoved bool
	// Identity is the removed stream's own identity.
	Identity ClientIdentity
	// TokenStreams and InstanceStreams are the counts after the unregister.
	TokenStreams    int
	InstanceStreams int
}

// Register adds a new stream for a broker token. It reports whether this
// stream took the token from zero connections to one; see RegisterStream.
func (r *ClientRegistry) Register(token broker.Token, identity ClientIdentity, stream *StreamHandle) (bool, error) {
	res, err := r.RegisterStream(token, identity, stream)
	return res.FirstForToken, err
}

// RegisterStream adds a new stream for a broker token, enforcing the
// per-token stream cap. FirstForToken reports the token's 0->1 connection
// edge, which is the only change BROKER_SERVER needs to hear about — the
// mirror of the 1->0 edge Unregister returns. Stream count is the counter
// behind both edges, and both are computed under the token's lock, so
// concurrent stream opens cannot both see themselves as the transition.
// Identity is client-supplied and informational: a tenant mismatch across
// streams of the same token is logged as likely agent misconfiguration but
// never rejects the stream — the token, not the claimed identity, is the
// credential (the first-seen identity remains the entry's display identity).
//
// A new stream goes straight to a waiting dispatch if there is one.
func (r *ClientRegistry) RegisterStream(token broker.Token, identity ClientIdentity, stream *StreamHandle) (RegisterResult, error) {
	key := token.Hashed()
	for {
		e := r.lookup(key)
		if e == nil {
			fresh := &clientEntry{
				key:       key,
				Token:     token,
				streams:   make(map[string]*StreamHandle),
				instances: make(map[string]int),
			}
			v, _ := r.entries.LoadOrStore(key, fresh)
			e = v.(*clientEntry)
		}

		e.mu.Lock()
		if e.dead {
			// Its last stream left between our lookup and our lock.
			e.mu.Unlock()
			continue
		}
		res, existingTenant, err := r.addStreamLocked(e, identity, stream)
		e.mu.Unlock()

		if err != nil {
			return RegisterResult{}, err
		}
		r.streams.Add(1)
		if res.FirstForToken {
			r.tokens.Add(1)
			r.logger.Info("Registered new client",
				append(identity.LogFields(token), zap.String("streamId", stream.StreamID))...,
			)
			return res, nil
		}
		if existingTenant != identity.TenantID {
			r.logger.Warn("Streams on the same token claim different tenant_ids; likely agent misconfiguration (identity is informational only)",
				zap.String("existingTenantId", existingTenant),
				zap.String("newTenantId", identity.TenantID),
				zap.String("streamId", stream.StreamID),
			)
		}
		// Debug: the entry already existed, so the token's reachability here
		// has not changed — only its stream count. Registered new client
		// above is the transition, and stays at Info.
		r.logger.Debug("Added stream to existing client entry",
			append(identity.LogFields(token),
				zap.String("streamId", stream.StreamID),
				zap.Int("totalStreams", res.TokenStreams),
			)...,
		)
		return res, nil
	}
}

// addStreamLocked adds stream to a live entry. It returns the entry's
// identity's tenant from before the add, for the mismatch warning. Callers
// hold e.mu.
func (r *ClientRegistry) addStreamLocked(e *clientEntry, identity ClientIdentity, stream *StreamHandle) (RegisterResult, string, error) {
	first := len(e.streams) == 0
	if first {
		e.identity = identity
	}
	existingTenant := e.identity.TenantID
	if limit := int(r.maxStreamsPerToken.Load()); limit > 0 && len(e.streams) >= limit {
		return RegisterResult{}, existingTenant, fmt.Errorf("%w (%d)", ErrTokenStreamCap, limit)
	}

	stream.Identity = identity
	stream.entry.Store(e)
	e.streams[stream.StreamID] = stream
	e.instances[identity.InstanceID]++
	e.offerLocked(stream)

	instanceStreams := e.instances[identity.InstanceID]
	return RegisterResult{
		FirstForToken:    first,
		FirstForInstance: instanceStreams == 1,
		TokenStreams:     len(e.streams),
		InstanceStreams:  instanceStreams,
	}, existingTenant, nil
}

// IsBrokerServerRegistered reports whether the client-connected notification
// for this token has landed. The flag lives on the client entry, so a token
// that loses every connection clears it and its reconnect is announced afresh
// rather than assumed known.
func (r *ClientRegistry) IsBrokerServerRegistered(token broker.Token) bool {
	e := r.lookup(token.Hashed())
	return e != nil && e.BrokerServerRegistered.Load()
}

// Unregister removes a specific stream for a token.
// If it was the last stream, the entire entry is removed.
// Returns true if the entire entry was removed.
func (r *ClientRegistry) Unregister(token broker.Token, streamID string) bool {
	return r.UnregisterStream(token, streamID).TokenRemoved
}

// UnregisterStream removes a specific stream for a token, removing the entry
// when it was the last one, and reports what changed. Removing the last
// stream wakes every dispatch waiting on the token with nil: there is
// nothing left here for them to wait for.
func (r *ClientRegistry) UnregisterStream(token broker.Token, streamID string) UnregisterResult {
	e := r.lookup(token.Hashed())
	if e == nil {
		return UnregisterResult{}
	}

	e.mu.Lock()
	stream, ok := e.streams[streamID]
	if !ok || e.dead {
		e.mu.Unlock()
		return UnregisterResult{}
	}

	delete(e.streams, streamID)
	if !stream.busy.Load() {
		e.removeIdleLocked(stream)
	}

	instanceID := stream.Identity.InstanceID
	e.instances[instanceID]--
	instanceStreams := e.instances[instanceID]
	if instanceStreams <= 0 {
		delete(e.instances, instanceID)
		instanceStreams = 0
	}
	res := UnregisterResult{
		Found:           true,
		InstanceRemoved: instanceStreams == 0,
		Identity:        stream.Identity,
		TokenStreams:    len(e.streams),
		InstanceStreams: instanceStreams,
	}

	if len(e.streams) == 0 {
		e.dead = true
		// Under e.mu, so no register can find this entry live after it is
		// gone from the map.
		r.entries.CompareAndDelete(e.key, e)
		for front := e.waiters.Front(); front != nil; front = e.waiters.Front() {
			w := e.waiters.Remove(front).(*Waiter)
			w.elem = nil
			w.c <- nil
		}
		res.TokenRemoved = true
	}
	e.mu.Unlock()

	r.streams.Add(-1)
	if res.TokenRemoved {
		r.tokens.Add(-1)
		r.logger.Info("Removed client entry (last stream closed)",
			append(stream.Identity.LogFields(token), zap.String("streamId", streamID))...,
		)
		return res
	}

	// Debug: streams remain, so the token is still reachable here. Losing the
	// last one is the event that matters, and it is logged at Info above.
	r.logger.Debug("Removed stream from client entry",
		append(stream.Identity.LogFields(token),
			zap.String("streamId", streamID),
			zap.Int("remainingStreams", res.TokenStreams),
		)...,
	)
	return res
}

// GetIdentity returns the identity for a token, or nil if not found.
func (r *ClientRegistry) GetIdentity(token broker.Token) *ClientIdentity {
	e := r.lookup(token.Hashed())
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// An entry with no streams is either gone or not yet populated by the
	// register that created it; either way there is no identity yet.
	if e.dead || len(e.streams) == 0 {
		return nil
	}
	id := e.identity
	return &id
}

// AcquireIdleStream returns an idle stream handle for dispatching, marked
// busy. Returns (nil, false) when the token has no streams at all, and
// (nil, true) when streams exist but all are busy. It never waits; Acquire
// is the variant that queues.
//
// The caller owns the returned stream's busy flag and must call Release()
// when the call fully terminates.
func (r *ClientRegistry) AcquireIdleStream(token broker.Token) (handle *StreamHandle, allBusy bool) {
	e := r.lookup(token.Hashed())
	if e == nil {
		return nil, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dead || len(e.streams) == 0 {
		return nil, false
	}
	if s := e.popIdleLocked(); s != nil {
		return s, false
	}
	return nil, true
}

// Acquire takes an idle stream for the token, marked busy, or -- when every
// stream is busy -- queues a Waiter that will be handed the next stream to
// come free, in arrival order. Both are nil when the token has no streams
// here.
//
// This is the hot path: one call per dispatch, O(1), and it locks only this
// token.
//
// The caller owns a returned or delivered stream's busy flag and must call
// Release() when the call fully terminates.
func (r *ClientRegistry) Acquire(token broker.Token) (*StreamHandle, *Waiter) {
	e := r.lookup(token.Hashed())
	if e == nil {
		return nil, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dead || len(e.streams) == 0 {
		return nil, nil
	}
	if s := e.popIdleLocked(); s != nil {
		return s, nil
	}
	w := &Waiter{c: make(chan *StreamHandle, 1), entry: e}
	w.elem = e.waiters.PushBack(w)
	return nil, w
}

// StreamSnapshot is a token's streams on this server at one moment: how many
// there are, how many were carrying a call, how many dispatches were queued
// for one, and how they split across the agent instances that opened them.
// It exists to explain a failed dispatch, so it is taken only after one has
// failed.
type StreamSnapshot struct {
	Streams int
	Busy    int
	// Waiters is how many dispatches were queued for a stream, including
	// the one taking the snapshot if it was still waiting.
	Waiters   int
	Instances []InstanceStreams
}

// Idle is the streams that were free to take a call.
func (s StreamSnapshot) Idle() int { return s.Streams - s.Busy }

// InstanceStreams is one agent instance's share of a token's streams.
type InstanceStreams struct {
	InstanceID string
	Streams    int
	Busy       int
}

// Snapshot reports the token's streams on this server. Instances are sorted
// by ID so the same state always logs the same way. A token with no streams
// here returns the zero snapshot.
func (r *ClientRegistry) Snapshot(token broker.Token) StreamSnapshot {
	e := r.lookup(token.Hashed())
	if e == nil {
		return StreamSnapshot{}
	}

	e.mu.Lock()
	if e.dead {
		e.mu.Unlock()
		return StreamSnapshot{}
	}
	snap := StreamSnapshot{Streams: len(e.streams), Waiters: e.waiters.Len()}
	byInstance := make(map[string]*InstanceStreams, len(e.instances))
	for _, s := range e.streams {
		inst := byInstance[s.Identity.InstanceID]
		if inst == nil {
			inst = &InstanceStreams{InstanceID: s.Identity.InstanceID}
			byInstance[s.Identity.InstanceID] = inst
		}
		inst.Streams++
		if s.Busy() {
			inst.Busy++
			snap.Busy++
		}
	}
	e.mu.Unlock()

	snap.Instances = make([]InstanceStreams, 0, len(byInstance))
	for _, inst := range byInstance {
		snap.Instances = append(snap.Instances, *inst)
	}
	slices.SortFunc(snap.Instances, func(a, b InstanceStreams) int {
		return strings.Compare(a.InstanceID, b.InstanceID)
	})
	return snap
}

// SetBrokerServerRegistered marks a token as successfully registered with BROKER_SERVER.
func (r *ClientRegistry) SetBrokerServerRegistered(token broker.Token) {
	if e := r.lookup(token.Hashed()); e != nil {
		e.BrokerServerRegistered.Store(true)
	}
}

// ForEach calls fn for each registered client entry. Used for periodic
// re-registration. It holds no lock while fn runs; a token connecting or
// disconnecting meanwhile may or may not be visited.
func (r *ClientRegistry) ForEach(fn func(token broker.Token, identity ClientIdentity)) {
	r.entries.Range(func(_, v any) bool {
		e := v.(*clientEntry)
		e.mu.Lock()
		live, id := !e.dead && len(e.streams) > 0, e.identity
		e.mu.Unlock()
		if live {
			fn(e.Token, id)
		}
		return true
	})
}

// Count returns the number of registered client entries.
func (r *ClientRegistry) Count() int {
	return int(r.tokens.Load())
}

// StreamCount returns the total number of active streams across all clients.
func (r *ClientRegistry) StreamCount() int {
	return int(r.streams.Load())
}

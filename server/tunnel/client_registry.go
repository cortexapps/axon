package tunnel

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"go.uber.org/zap"
)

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
	// response received on this stream. Used by AcquireIdleStream to prefer
	// healthy streams.
	LastSuccessAt atomic.Int64

	// busy is true while a call is in flight on this stream. Each stream
	// carries at most one call at a time; the dispatcher acquires the stream
	// before sending CallStart and releases it when the call fully
	// terminates. That one-call-per-stream rule is what makes a busy stream
	// genuinely unavailable, which is in turn what gives dispatch its
	// backpressure: an agent that falls behind stops offering idle streams.
	busy atomic.Bool

	// onRelease returns the stream to its entry's idle stack. Set by the
	// registry at Register time; nil for handles that were never registered.
	onRelease func()

	// EndAt is the UnixNano instant this stream reaches the server's maximum
	// stream age and may be ended once idle; zero never. Set before Register.
	EndAt int64
	// End tells the agent the server is ending this stream (StreamEnd) and
	// then closes it. Called only on a stream ClaimAged has taken out of
	// dispatch.
	End func(reason pb.StreamEnd_Reason)
	// ending marks a stream claimed to be ended. It is busy, so dispatch
	// skips it, but it is still registered until its handler returns, and
	// ClaimAged must not count it as one the token keeps.
	ending atomic.Bool
	// idleSince is the UnixNano instant the stream last became idle: when it
	// registered or when its last call released it.
	idleSince atomic.Int64
}

// TryAcquire marks the stream busy. Returns false if it was already busy.
func (s *StreamHandle) TryAcquire() bool {
	return s.busy.CompareAndSwap(false, true)
}

// Release marks the stream idle again and returns it to the idle stack. The
// compare-and-swap makes a double Release a no-op, so a call that both fails
// and then finishes cannot enqueue the stream twice.
func (s *StreamHandle) Release() {
	if !s.busy.CompareAndSwap(true, false) {
		return
	}
	s.idleSince.Store(time.Now().UnixNano())
	if s.onRelease != nil {
		s.onRelease()
	}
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
	Identity               ClientIdentity
	Token                  broker.Token
	Streams                map[string]*StreamHandle // streamID -> handle
	BrokerServerRegistered atomic.Bool

	// instances counts streams per agent instance ID, so an agent arriving or
	// leaving can be logged once rather than once per stream.
	instances map[string]int

	// idle holds the streams believed to be idle, so dispatch can take one
	// in O(1) instead of scanning every stream on the token. It has its own
	// lock: acquire and release hold the registry lock only for reading.
	idle idleStack
}

// holds reports whether s is still the registered handle for its stream ID.
// Callers hold the registry lock, for reading at least.
func (e *clientEntry) holds(s *StreamHandle) bool {
	return e.Streams[s.StreamID] == s
}

// ErrTokenStreamCap is returned by Register when the token already holds
// the maximum allowed number of streams.
var ErrTokenStreamCap = errors.New("token is at its stream cap")

// ClientRegistry is a thread-safe registry of connected clients,
// keyed by hashed broker token.
type ClientRegistry struct {
	mu      sync.RWMutex
	entries map[string]*clientEntry // hashed token -> entry
	logger  *zap.Logger

	// maxStreamsPerToken caps streams per token; 0 means unlimited.
	maxStreamsPerToken int

	// entryCount and streamCount mirror len(entries) and the total of every
	// entry's Streams. Register and Unregister update them under mu. Count
	// and StreamCount read them without mu, so the health check never waits
	// on the registry lock.
	entryCount  atomic.Int64
	streamCount atomic.Int64
}

// NewClientRegistry creates a new client registry.
func NewClientRegistry(logger *zap.Logger) *ClientRegistry {
	return &ClientRegistry{
		entries: make(map[string]*clientEntry),
		logger:  logger,
	}
}

// SetMaxStreamsPerToken sets the per-token stream cap (0 = unlimited).
func (r *ClientRegistry) SetMaxStreamsPerToken(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.maxStreamsPerToken = n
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
// behind both edges, and both are computed under this lock, so concurrent
// stream opens cannot both see themselves as the transition. Identity is
// client-supplied and informational: a tenant mismatch across streams of the
// same token is logged as likely agent misconfiguration but never rejects
// the stream — the token, not the claimed identity, is the credential (the
// first-seen identity remains the entry's display identity).
func (r *ClientRegistry) RegisterStream(token broker.Token, identity ClientIdentity, stream *StreamHandle) (RegisterResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	stream.idleSince.Store(time.Now().UnixNano())
	key := token.Hashed()
	if existing, ok := r.entries[key]; ok {
		if existing.Identity.TenantID != identity.TenantID {
			r.logger.Warn("Streams on the same token claim different tenant_ids; likely agent misconfiguration (identity is informational only)",
				zap.String("existingTenantId", existing.Identity.TenantID),
				zap.String("newTenantId", identity.TenantID),
				zap.String("streamId", stream.StreamID),
			)
		}
		if r.maxStreamsPerToken > 0 && len(existing.Streams) >= r.maxStreamsPerToken {
			return RegisterResult{}, fmt.Errorf("%w (%d)", ErrTokenStreamCap, r.maxStreamsPerToken)
		}
		stream.Identity = identity
		if _, replaced := existing.Streams[stream.StreamID]; !replaced {
			r.streamCount.Add(1)
		}
		existing.Streams[stream.StreamID] = stream
		existing.instances[identity.InstanceID]++
		stream.onRelease = r.makeOnRelease(key, stream)
		existing.idle.push(stream)
		// Debug: the entry already existed, so the token's reachability here
		// has not changed — only its stream count. Registered new client
		// below is the transition, and stays at Info.
		r.logger.Debug("Added stream to existing client entry",
			append(identity.LogFields(token),
				zap.String("streamId", stream.StreamID),
				zap.Int("totalStreams", len(existing.Streams)),
			)...,
		)
		instanceStreams := existing.instances[identity.InstanceID]
		return RegisterResult{
			FirstForInstance: instanceStreams == 1,
			TokenStreams:     len(existing.Streams),
			InstanceStreams:  instanceStreams,
		}, nil
	}

	stream.Identity = identity
	entry := &clientEntry{
		Identity:  identity,
		Token:     token,
		Streams:   map[string]*StreamHandle{stream.StreamID: stream},
		instances: map[string]int{identity.InstanceID: 1},
	}
	stream.onRelease = r.makeOnRelease(key, stream)
	entry.idle.push(stream)
	r.entries[key] = entry
	r.entryCount.Add(1)
	r.streamCount.Add(1)

	r.logger.Info("Registered new client",
		append(identity.LogFields(token), zap.String("streamId", stream.StreamID))...,
	)
	return RegisterResult{
		FirstForToken:    true,
		FirstForInstance: true,
		TokenStreams:     1,
		InstanceStreams:  1,
	}, nil
}

// IsBrokerServerRegistered reports whether the client-connected notification
// for this token has landed. The flag lives on the client entry, so a token
// that loses every connection clears it and its reconnect is announced afresh
// rather than assumed known.
func (r *ClientRegistry) IsBrokerServerRegistered(token broker.Token) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, ok := r.entries[token.Hashed()]
	return ok && entry.BrokerServerRegistered.Load()
}

// makeOnRelease builds the callback that returns a stream to its entry's
// idle stack when its call finishes. It re-checks registration because a
// stream can die mid-call: the dispatcher still releases it, and by then the
// entry may be gone or the handle replaced.
func (r *ClientRegistry) makeOnRelease(key string, s *StreamHandle) func() {
	return func() {
		r.mu.RLock()
		defer r.mu.RUnlock()
		entry, ok := r.entries[key]
		if !ok || entry.Streams[s.StreamID] != s {
			return
		}
		entry.idle.push(s)
	}
}

// Unregister removes a specific stream for a token.
// If it was the last stream, the entire entry is removed.
// Returns true if the entire entry was removed.
func (r *ClientRegistry) Unregister(token broker.Token, streamID string) bool {
	return r.UnregisterStream(token, streamID).TokenRemoved
}

// UnregisterStream removes a specific stream for a token, removing the entry
// when it was the last one, and reports what changed.
func (r *ClientRegistry) UnregisterStream(token broker.Token, streamID string) UnregisterResult {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := token.Hashed()
	entry, ok := r.entries[key]
	if !ok {
		return UnregisterResult{}
	}
	stream, ok := entry.Streams[streamID]
	if !ok {
		return UnregisterResult{}
	}

	delete(entry.Streams, streamID)
	r.streamCount.Add(-1)
	entry.idle.remove(streamID)

	instanceID := stream.Identity.InstanceID
	entry.instances[instanceID]--
	instanceStreams := entry.instances[instanceID]
	if instanceStreams <= 0 {
		delete(entry.instances, instanceID)
		instanceStreams = 0
	}
	res := UnregisterResult{
		Found:           true,
		InstanceRemoved: instanceStreams == 0,
		Identity:        stream.Identity,
		TokenStreams:    len(entry.Streams),
		InstanceStreams: instanceStreams,
	}

	if len(entry.Streams) == 0 {
		delete(r.entries, key)
		r.entryCount.Add(-1)
		res.TokenRemoved = true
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
			zap.Int("remainingStreams", len(entry.Streams)),
		)...,
	)
	return res
}

// GetIdentity returns the identity for a token, or nil if not found.
func (r *ClientRegistry) GetIdentity(token broker.Token) *ClientIdentity {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, ok := r.entries[token.Hashed()]
	if !ok {
		return nil
	}
	id := entry.Identity
	return &id
}

// AcquireIdleStream returns an idle stream handle for dispatching, marked
// busy. Returns (nil, false) when the token has no streams at all, and
// (nil, true) when streams exist but all are busy — the signal the dispatcher
// turns into a brief wait, and thus into backpressure toward the caller.
//
// This is the hot path: one acquisition per dispatched call. It pops the idle
// stack rather than ranking every stream on the token, so cost does not grow
// with the agent's stream count.
//
// The caller owns the returned stream's busy flag and must call Release()
// when the call fully terminates.
func (r *ClientRegistry) AcquireIdleStream(token broker.Token) (handle *StreamHandle, allBusy bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, ok := r.entries[token.Hashed()]
	if !ok || len(entry.Streams) == 0 {
		return nil, false
	}

	if s := entry.idle.pop(entry.holds); s != nil {
		return s, false
	}

	// The stack is a hint and can drift empty while a stream is in fact
	// idle (a handle released after being unregistered, say). Falling back
	// to a scan keeps "all busy" honest — reporting a false all-busy would
	// stall dispatch until the caller's deadline for no reason. TryAcquire is
	// atomic, so the scan needs only the read lock that keeps Streams stable.
	for _, s := range entry.Streams {
		if s.TryAcquire() {
			return s, false
		}
	}

	return nil, true
}

// StreamSnapshot is a token's streams on this server at one moment: how many
// there are, how many were carrying a call, and how they split across the
// agent instances that opened them. It exists to explain a failed dispatch,
// so it is taken only after one has failed.
type StreamSnapshot struct {
	Streams   int
	Busy      int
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

// Snapshot reports the token's streams on this server. Busy comes from each
// stream's own flag, not the idle stack, which is only a hint. Instances are
// sorted by ID so the same state always logs the same way. A token with no
// streams here returns the zero snapshot.
func (r *ClientRegistry) Snapshot(token broker.Token) StreamSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entry, ok := r.entries[token.Hashed()]
	if !ok {
		return StreamSnapshot{}
	}
	snap := StreamSnapshot{Streams: len(entry.Streams)}
	byInstance := make(map[string]*InstanceStreams, len(entry.instances))
	for _, s := range entry.Streams {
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
	r.mu.RLock()
	defer r.mu.RUnlock()

	if entry, ok := r.entries[token.Hashed()]; ok {
		entry.BrokerServerRegistered.Store(true)
	}
}

// registeredClient is one entry as ForEach saw it.
type registeredClient struct {
	token    broker.Token
	identity ClientIdentity
}

// ForEach calls fn for each client entry that was registered when ForEach
// started. Periodic re-registration uses it, and fn makes an HTTP call there.
//
// ForEach copies the entries and releases the registry lock before the first
// call to fn. A slow fn therefore delays no stream open, stream close or
// dispatch. An entry can be unregistered before fn runs for it, so fn must
// check that the token is still registered before it acts on one.
func (r *ClientRegistry) ForEach(fn func(token broker.Token, identity ClientIdentity)) {
	r.mu.RLock()
	clients := make([]registeredClient, 0, len(r.entries))
	for _, entry := range r.entries {
		clients = append(clients, registeredClient{token: entry.Token, identity: entry.Identity})
	}
	r.mu.RUnlock()

	for _, c := range clients {
		fn(c.token, c.identity)
	}
}

// Count returns the number of registered client entries. It takes no lock.
func (r *ClientRegistry) Count() int {
	return int(r.entryCount.Load())
}

// StreamCount returns the total number of active streams across all clients.
// It takes no lock.
func (r *ClientRegistry) StreamCount() int {
	return int(r.streamCount.Load())
}

// ClaimAged takes up to limit streams that have reached their EndAt out of
// dispatch, for the caller to End. Each is marked busy, so no call can be
// handed to it, and ending, so later sweeps do not count it as kept.
//
// Eligible: EndAt reached, idle, and idle for at least quiet, so a stream
// between two calls of a burst is left alone. At most one per token per
// sweep, and never a token's last stream on this server: that would make the
// dispatcher drop and re-add the server for the token, and send any call in
// between to the no-tunnel path. Of the eligible, the most overdue go first.
func (r *ClientRegistry) ClaimAged(now time.Time, quiet time.Duration, limit int) []*StreamHandle {
	if limit <= 0 {
		return nil
	}
	nowNano := now.UnixNano()
	quietBefore := now.Add(-quiet).UnixNano()

	r.mu.Lock()
	defer r.mu.Unlock()

	type candidate struct {
		entry  *clientEntry
		stream *StreamHandle
	}
	var due []candidate
	for _, entry := range r.entries {
		kept := 0
		var oldest *StreamHandle
		for _, st := range entry.Streams {
			if st.ending.Load() {
				continue
			}
			kept++
			if st.EndAt == 0 || st.EndAt > nowNano || st.Busy() || st.idleSince.Load() > quietBefore {
				continue
			}
			if oldest == nil || st.EndAt < oldest.EndAt {
				oldest = st
			}
		}
		if oldest != nil && kept >= 2 {
			due = append(due, candidate{entry, oldest})
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].stream.EndAt < due[j].stream.EndAt })

	var claimed []*StreamHandle
	for _, c := range due {
		if len(claimed) == limit {
			break
		}
		// The busy flag is the claim: it fails if dispatch took the stream
		// since the scan above, and once held, dispatch skips the stream.
		if !c.stream.TryAcquire() {
			continue
		}
		c.stream.ending.Store(true)
		c.entry.idle.remove(c.stream.StreamID)
		claimed = append(claimed, c.stream)
	}
	return claimed
}

package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"github.com/cortexapps/axon-server/config"
	"github.com/cortexapps/axon-server/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// agedHandle is a registered-looking stream that reached its age at endAt.
func agedHandle(id string, endAt time.Time) *StreamHandle {
	return &StreamHandle{StreamID: id, EndAt: endAt.UnixNano(), Send: func(*pb.ServerFrame) error { return nil }}
}

func registerAll(t *testing.T, r *ClientRegistry, token string, hs ...*StreamHandle) {
	t.Helper()
	for _, h := range hs {
		_, err := r.RegisterStream(broker.NewToken(token), ClientIdentity{InstanceID: "i-1"}, h)
		require.NoError(t, err)
	}
}

func ids(hs []*StreamHandle) []string {
	var out []string
	for _, h := range hs {
		out = append(out, h.StreamID)
	}
	return out
}

func TestClaimAged_NeverTakesATokensLastStream(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	now := time.Now()
	registerAll(t, r, "solo", agedHandle("only", now.Add(-time.Hour)))

	// Leaving would drop the server from the dispatcher's list for the token.
	require.Empty(t, r.ClaimAged(now.Add(time.Hour), time.Second, 10))
}

func TestClaimAged_OnePerTokenPerSweepAndKeepsOne(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	now := time.Now()
	registerAll(t, r, "tok",
		agedHandle("a", now.Add(-3*time.Hour)),
		agedHandle("b", now.Add(-2*time.Hour)),
		agedHandle("c", now.Add(-1*time.Hour)))
	later := now.Add(time.Hour)

	require.Equal(t, []string{"a"}, ids(r.ClaimAged(later, time.Second, 10)), "most overdue, one per sweep")
	require.Equal(t, []string{"b"}, ids(r.ClaimAged(later, time.Second, 10)),
		"a is still registered until its handler returns, but no longer counts as kept")
	require.Empty(t, r.ClaimAged(later, time.Second, 10), "c is the last stream not being ended")
}

func TestClaimAged_SkipsWhatIsNotDue(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	now := time.Now()
	busy := agedHandle("busy", now.Add(-time.Hour))
	notDue := agedHandle("not-due", now.Add(time.Hour))
	never := &StreamHandle{StreamID: "never", Send: func(*pb.ServerFrame) error { return nil }}
	keep := agedHandle("keep", now.Add(24*time.Hour))
	registerAll(t, r, "tok", busy, notDue, never, keep)
	require.True(t, busy.TryAcquire())

	require.Empty(t, r.ClaimAged(now, time.Second, 10))
}

func TestClaimAged_WaitsForQuiet(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	now := time.Now()
	registerAll(t, r, "tok", agedHandle("a", now.Add(-time.Hour)), agedHandle("b", now.Add(24*time.Hour)))

	require.Empty(t, r.ClaimAged(now, time.Minute, 10), "registered just now, so not quiet for a minute")
	require.Len(t, r.ClaimAged(now.Add(2*time.Minute), time.Minute, 10), 1)
}

func TestClaimAged_LimitTakesMostOverdueAcrossTokens(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	now := time.Now()
	for i, tok := range []string{"t1", "t2", "t3"} {
		registerAll(t, r, tok,
			agedHandle(tok+"-due", now.Add(-time.Duration(i+1)*time.Hour)),
			agedHandle(tok+"-keep", now.Add(24*time.Hour)))
	}
	require.Equal(t, []string{"t3-due", "t2-due"}, ids(r.ClaimAged(now.Add(time.Hour), time.Second, 2)))
}

func TestClaimAged_ClaimedStreamIsOutOfDispatch(t *testing.T) {
	r := NewClientRegistry(zap.NewNop())
	now := time.Now()
	due := agedHandle("due", now.Add(-time.Hour))
	other := agedHandle("other", now.Add(24*time.Hour))
	registerAll(t, r, "tok", due, other)

	require.Len(t, r.ClaimAged(now.Add(time.Hour), time.Second, 10), 1)
	got, _ := r.AcquireIdleStream(broker.NewToken("tok"))
	require.Same(t, other, got, "dispatch must never be handed a stream being ended")
	again, allBusy := r.AcquireIdleStream(broker.NewToken("tok"))
	require.Nil(t, again)
	require.True(t, allBusy)
}

func TestMaxAgeLimit(t *testing.T) {
	assert.Equal(t, 0, maxAgeLimit(0, 30*time.Minute))
	assert.Equal(t, 0, maxAgeLimit(10, 0))
	assert.Equal(t, 1, maxAgeLimit(10, 30*time.Minute), "at least one, so few streams still turn over")
	// 1800 streams over 30m in 10s sweeps: 10 per sweep.
	assert.Equal(t, 10, maxAgeLimit(1800, 30*time.Minute))
}

func TestStreamEndAt_JitteredWithinTenPercent(t *testing.T) {
	opened := time.Now()
	for range 1000 {
		got := time.Duration(streamEndAt(opened, time.Hour) - opened.UnixNano())
		require.GreaterOrEqual(t, got, 54*time.Minute)
		require.LessOrEqual(t, got, 66*time.Minute)
	}
}

// Over the wire: the agent hears StreamEnd, then the stream ends cleanly
// (EOF, not an error status), and the token keeps its other stream.
func TestTunnel_MaxAge_SendsStreamEndThenCloses(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	cfg := config.Config{ServerID: "test-server", HeartbeatInterval: 30 * time.Second, StreamMaxAge: time.Minute}
	registry := NewClientRegistry(logger)
	svc := NewService(cfg, logger, registry, broker.NewClient("", "test-server", logger), metrics.New("test-server"))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	pb.RegisterTunnelServiceServer(grpcServer, svc)
	go func() { _ = grpcServer.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close(); grpcServer.Stop() })
	client := pb.NewTunnelServiceClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	open := func() pb.TunnelService_TunnelClient {
		stream, err := client.Tunnel(ctx)
		require.NoError(t, err)
		require.NoError(t, stream.Send(&pb.ClientFrame{Msg: &pb.ClientFrame_Hello{Hello: &pb.ClientHello{
			BrokerToken: "aged-token", InstanceId: "i-1",
		}}}))
		msg, err := stream.Recv()
		require.NoError(t, err)
		require.NotNil(t, msg.GetHello())
		return stream
	}
	streams := []pb.TunnelService_TunnelClient{open(), open()}
	require.Equal(t, 2, registry.StreamCount())

	// An hour on, both are past their age and long quiet; one may go.
	require.Equal(t, 1, svc.endAgedStreams(time.Now().Add(time.Hour), cfg.StreamMaxAge))

	// Whichever was chosen hears StreamEnd and then a clean end of stream.
	ended := make(chan error, 2)
	for _, st := range streams {
		go func() {
			msg, err := st.Recv()
			if err != nil {
				ended <- err
				return
			}
			if msg.GetStreamEnd().GetReason() != pb.StreamEnd_MAX_AGE {
				ended <- errors.New("first frame after hello was not StreamEnd{MAX_AGE}")
				return
			}
			_, err = st.Recv()
			ended <- err
		}()
	}
	select {
	case err := <-ended:
		require.ErrorIs(t, err, io.EOF, "a planned end is a clean close, not an error status")
	case <-time.After(5 * time.Second):
		t.Fatal("no stream was ended")
	}

	require.Eventually(t, func() bool { return registry.StreamCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 0, svc.endAgedStreams(time.Now().Add(time.Hour), cfg.StreamMaxAge), "the token's last stream stays")

	require.Eventually(t, func() bool {
		for _, e := range logs.FilterMessage("Tunnel stream closed").All() {
			if e.ContextMap()["reason"] == closeMaxAge {
				return e.Level == zapcore.DebugLevel
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "a planned end is logged at Debug with reason max_age")
}

// A stream that cannot take StreamEnd (its send blocks) is closed anyway once
// the send times out. Claimed streams are busy and so exempt from the
// heartbeat timeout, so nothing else would ever reap one.
func TestTunnel_MaxAge_ClosesEvenWhenSendBlocks(t *testing.T) {
	cfg := config.Config{ServerID: "test-server", HeartbeatInterval: 30 * time.Second, StreamMaxAge: time.Minute}
	logger := zap.NewNop()
	registry := NewClientRegistry(logger)
	svc := NewService(cfg, logger, registry, broker.NewClient("", "test-server", logger), metrics.New("test-server"))

	block := make(chan struct{})
	defer close(block)
	var closed atomic.Bool
	stuck := &StreamHandle{
		StreamID: "stuck",
		EndAt:    time.Now().Add(-time.Hour).UnixNano(),
		Send:     func(*pb.ServerFrame) error { <-block; return nil },
	}
	// Mirror the service's End with a short timeout, as the wiring in Tunnel
	// does with streamEndSendTimeout.
	stuck.End = func(reason pb.StreamEnd_Reason) {
		sent := make(chan struct{})
		go func() { defer close(sent); _ = stuck.Send(&pb.ServerFrame{}) }()
		select {
		case <-sent:
		case <-time.After(50 * time.Millisecond):
		}
		closed.Store(true)
	}
	registerAll(t, registry, "tok", stuck, agedHandle("keep", time.Now().Add(24*time.Hour)))

	start := time.Now()
	require.Equal(t, 1, svc.endAgedStreams(time.Now().Add(time.Hour), cfg.StreamMaxAge))
	require.Less(t, time.Since(start), 20*time.Millisecond, "the sweep must not wait on a slow send")
	require.Eventually(t, closed.Load, time.Second, 5*time.Millisecond)
}

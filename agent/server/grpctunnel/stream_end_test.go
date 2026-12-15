package grpctunnel

import (
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/cortexapps/axon/.generated/proto/github.com/cortexapps/axon/tunnelpb"
	"github.com/cortexapps/axon/config"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The server ends streams that reach its STREAM_MAX_AGE so the load balancer
// can place them again. Said first with StreamEnd, the close is a planned
// recycle: reopened at once, no warning, no reconnect counted. Without it,
// the same close is a dropped stream, which is what older agents see.

// endFirstStream is a fake server whose first stream is ended by the server,
// after sending StreamEnd when sayWhy is set. Every later stream stays open.
func endFirstStream(sayWhy bool, opened *atomic.Int32) *fakeTunnelService {
	return &fakeTunnelService{behavior: serverBehavior{
		serverID: "srv-a",
		onStream: func(stream pb.TunnelService_TunnelServer, _ *pb.ClientHello) error {
			if opened.Add(1) == 1 {
				if sayWhy {
					if err := stream.Send(&pb.ServerFrame{Msg: &pb.ServerFrame_StreamEnd{
						StreamEnd: &pb.StreamEnd{Reason: pb.StreamEnd_MAX_AGE},
					}}); err != nil {
						return err
					}
				}
				return nil // the server ends the stream: the agent sees EOF
			}
			for {
				if _, err := stream.Recv(); err != nil {
					return err
				}
			}
		},
	}}
}

// runEndFirstStream starts an agent against endFirstStream and returns it
// with its logs once the ended stream has been replaced.
func runEndFirstStream(t *testing.T, sayWhy bool) (*tunnelClient, *observer.ObservedLogs) {
	t.Helper()
	var opened atomic.Int32
	addr, stop := startFakeServer(t, endFirstStream(sayWhy, &opened))
	t.Cleanup(stop)

	tc, _ := newTestClient(t, config.AgentConfig{}, &fakeRegistration{serverURI: addr, tokens: []string{"tok"}})
	core, logs := observer.New(zapcore.DebugLevel)
	tc.logger = zap.New(core)
	startClientWithEnv(t, tc, addr, "tok")
	t.Cleanup(func() { tc.Close() })

	waitFor(t, 5*time.Second, func() bool { return opened.Load() >= 2 })
	return tc, logs
}

func TestStreamEnd_ReopensQuietly(t *testing.T) {
	tc, logs := runEndFirstStream(t, true)
	waitFor(t, 5*time.Second, func() bool { return counterVecValue(t, tc.serverStreamEnds, "MAX_AGE") == 1 })

	// The worker handles the close right after the end, so a warning or a
	// reconnect would show up well within this window.
	assert.Never(t, func() bool {
		return counterVecValue(t, tc.reconnectsTotal, "") > 0 ||
			logs.FilterMessage("Tunnel slot stream ended; will retry").Len() > 0 ||
			logs.FilterMessage("Tunnel stream re-established after failure").Len() > 0
	}, 500*time.Millisecond, 10*time.Millisecond, "a planned end is neither a reconnect nor a warning")

	ended := logs.FilterMessage("Tunnel server is ending this stream; reopening").All()
	if assert.Len(t, ended, 1) {
		assert.Equal(t, zapcore.DebugLevel, ended[0].Level)
		assert.Equal(t, "MAX_AGE", ended[0].ContextMap()["reason"])
	}
}

// The same close without StreamEnd is what an agent that predates the
// message sees from a new server: a dropped stream, recovered from.
func TestStreamEnd_WithoutItIsADroppedStream(t *testing.T) {
	tc, logs := runEndFirstStream(t, false)

	waitFor(t, 5*time.Second, func() bool { return counterVecValue(t, tc.reconnectsTotal, "") >= 1 })
	assert.Equal(t, 1, logs.FilterMessage("Tunnel slot stream ended; will retry").Len())
	assert.Zero(t, counterVecValue(t, tc.serverStreamEnds, "MAX_AGE"))
}

// The server only ends idle streams, but if a call is somehow in flight the
// agent leaves the close to the server rather than cut the call short.
func TestStreamEnd_LeavesCloseToServerWhileCallActive(t *testing.T) {
	tc, _ := newTestClient(t, config.AgentConfig{}, &fakeRegistration{})
	table := newTestCallTable(t)
	table.add(&agentCall{id: "c1", cancel: func() {}})

	var cancelled atomic.Bool
	sc := newTestStreamCtx(nil)
	sc.ts.cancel = func() { cancelled.Store(true) }

	tc.handleStreamEnd(sc, table, &pb.StreamEnd{Reason: pb.StreamEnd_MAX_AGE})
	assert.False(t, cancelled.Load())
	assert.True(t, sc.ts.retiring.Load(), "the end that follows is still planned")
	assert.True(t, sc.ts.recycling.Load())

	table.remove("c1")
	tc.handleStreamEnd(sc, table, &pb.StreamEnd{})
	assert.True(t, cancelled.Load(), "idle: the agent closes its side at once")
}

package tunnel

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/cortexapps/axon-server/.generated/proto/tunnelpb"
	"github.com/cortexapps/axon-server/broker"
	"github.com/cortexapps/axon-server/config"
	"github.com/cortexapps/axon-server/metrics"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// startServiceWithHandlers is startTestService with access to the Service, so
// a test can install the dispatcher-side handlers.
func startServiceWithHandlers(t *testing.T) (*Service, *ClientRegistry, pb.TunnelServiceClient) {
	t.Helper()
	logger := zap.NewNop()
	registry := NewClientRegistry(logger)
	svc := NewService(config.Config{ServerID: "test-server", HeartbeatInterval: 30 * time.Second},
		logger, registry, broker.NewClient("", "test-server", logger), metrics.New("test-server"))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	pb.RegisterTunnelServiceServer(grpcServer, svc)
	go func() { _ = grpcServer.Serve(lis) }()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Close()
		grpcServer.Stop()
	})
	return svc, registry, pb.NewTunnelServiceClient(conn)
}

func openStream(t *testing.T, ctx context.Context, client pb.TunnelServiceClient, token string) pb.TunnelService_TunnelClient {
	t.Helper()
	stream, err := client.Tunnel(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&pb.ClientFrame{Msg: &pb.ClientFrame_Hello{Hello: &pb.ClientHello{BrokerToken: token}}}))
	msg, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, msg.GetHello())
	return stream
}

// The stream-close handler fails the closing stream's call, which releases
// the stream. It must run after the stream is unregistered: a release of a
// still-registered stream hands it to the next waiting dispatch, sending
// that dispatch's call down a stream that is going away.
func TestCleanupStream_UnregistersBeforeCloseHandler(t *testing.T) {
	svc, registry, client := startServiceWithHandlers(t)

	var seen atomic.Int32
	seen.Store(-1)
	svc.SetStreamCloseHandler(func(string) { seen.Store(int32(registry.StreamCount())) })

	ctx, cancel := context.WithCancel(context.Background())
	openStream(t, ctx, client, "tok-close-order")
	require.Equal(t, 1, registry.StreamCount())

	cancel()
	require.Eventually(t, func() bool { return seen.Load() >= 0 }, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 0, seen.Load(), "close handler ran while the stream was still registered")
}

// Handlers are read on every frame without a lock; replacing one while
// frames flow must be race-free and take effect. Run with -race.
func TestFrameHandler_SwapWhileFramesFlow(t *testing.T) {
	svc, _, client := startServiceWithHandlers(t)

	var first, second atomic.Int32
	svc.SetFrameHandler(func(string, *pb.CallFrame) { first.Add(1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := openStream(t, ctx, client, "tok-swap")

	sendFrame := func() {
		require.NoError(t, stream.Send(&pb.ClientFrame{Msg: &pb.ClientFrame_Call{Call: &pb.CallFrame{CallId: "c"}}}))
	}
	// Frames are handled asynchronously; wait until the first handler has
	// seen some before swapping it.
	require.Eventually(t, func() bool {
		sendFrame()
		return first.Load() > 0
	}, 5*time.Second, time.Millisecond)

	// Swap while frames are still flowing.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			if stream.Send(&pb.ClientFrame{Msg: &pb.ClientFrame_Call{Call: &pb.CallFrame{CallId: "c"}}}) != nil {
				return
			}
		}
	}()
	svc.SetFrameHandler(func(string, *pb.CallFrame) { second.Add(1) })
	<-done
	require.Eventually(t, func() bool {
		sendFrame()
		return second.Load() > 0
	}, 5*time.Second, time.Millisecond)
}

// Command k8s-agent reports a cluster's workloads to Cortex. It runs as an
// Axon handler: the Axon agent in the same container schedules it and sends
// what it produces to Cortex.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	axon "github.com/cortexapps/axon-go"
	pb "github.com/cortexapps/axon-go/.generated/proto/github.com/cortexapps/axon"
	"go.uber.org/zap"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/cortexapps/axon/k8s-agent/internal/collect"
	"github.com/cortexapps/axon/k8s-agent/internal/config"
	"github.com/cortexapps/axon/k8s-agent/internal/kube"
	"github.com/cortexapps/axon/k8s-agent/internal/push"
	"github.com/cortexapps/axon/k8s-agent/internal/snapshot"
	"github.com/cortexapps/axon/k8s-agent/internal/version"
)

// syncInterval is the Kotlin agent's schedule: a snapshot every 5 minutes,
// starting at startup.
const syncInterval = 5 * time.Minute

const (
	// agentGRPCAddr is where the Axon SDK connects by default.
	agentGRPCAddr = "localhost:50051"
	// agentStartTimeout bounds how long to wait for the Axon agent to come up.
	agentStartTimeout = 2 * time.Minute
)

var runner *snapshot.Runner

// k8sSnapshot is the Axon handler. Axon names a handler after its Go function,
// so this name is what the agent's handler history shows; keep it a named
// top-level function rather than a closure.
func k8sSnapshot(ctx axon.HandlerContext) error {
	runCtx, cancel := context.WithTimeout(ctx, syncInterval)
	defer cancel()
	return runner.Run(runCtx, ctx.Logger())
}

func main() {
	logger, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = logger.Sync() }()

	if err := run(logger); err != nil {
		logger.Fatal("k8s agent stopped", zap.Error(err))
	}
}

func run(logger *zap.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	restCfg, err := kube.Config()
	if err != nil {
		return fmt.Errorf("loading Kubernetes configuration: %w", err)
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return err
	}

	collector := collect.New(client, dyn, cfg.Collect.Kinds, logger)
	runner = snapshot.New(collector.Collect, push.NewClient(cfg.AgentHTTPPort).Post,
		cfg.Collect.Trim, cfg.Collect.Fields, cfg.Cluster, version.Version)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The SDK fails a registration made before the agent listens, and won't
	// retry it, so wait for the agent first.
	if err := waitForAgent(ctx, cfg.AgentHTTPPort, agentStartTimeout); err != nil {
		return err
	}

	agent := axon.NewAxonAgent()
	if _, err := agent.RegisterHandler(k8sSnapshot,
		axon.WithInvokeOption(pb.HandlerInvokeType_RUN_NOW, ""),
		axon.WithInvokeOption(pb.HandlerInvokeType_RUN_INTERVAL, syncInterval.String()),
		axon.WithTimeout(syncInterval),
	); err != nil {
		return fmt.Errorf("registering the snapshot handler with the Axon agent: %w", err)
	}

	logger.Info("Cortex k8s agent started",
		zap.String("version", version.Version),
		zap.String("cluster", cfg.Cluster),
		zap.Any("kinds", cfg.Collect.Kinds),
		zap.Duration("interval", syncInterval),
	)

	err = runUntilDone(ctx, agent.Run)
	logger.Info("Cortex k8s agent stopping", zap.Error(err))
	return err
}

// runUntilDone runs run and returns when it does or when ctx is cancelled,
// whichever is first. The SDK's dispatch stream doesn't watch ctx, so after a
// SIGTERM agent.Run can stay blocked receiving; returning anyway lets the pod
// stop at once instead of waiting to be killed. A snapshot in progress is
// abandoned, and the next start sends a fresh one.
func runUntilDone(ctx context.Context, run func(context.Context) error) error {
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	select {
	case err := <-done:
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	case <-ctx.Done():
		return nil
	}
}

// waitForAgent waits until the Axon agent answers its health check and accepts
// gRPC connections.
func waitForAgent(ctx context.Context, httpPort int, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	healthURL := "http://" + net.JoinHostPort("localhost", strconv.Itoa(httpPort)) + "/__axon/healthcheck"
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		if agentReady(ctx, client, healthURL) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the Axon agent did not start within %s: %w", timeout, ctx.Err())
		case <-ticker.C:
		}
	}
}

func agentReady(ctx context.Context, client *http.Client, healthURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", agentGRPCAddr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Package snapshot builds one cluster snapshot and sends it to Cortex.
package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/cortexapps/axon/k8s-agent/internal/collect"
	"github.com/cortexapps/axon/k8s-agent/internal/fields"
	"github.com/cortexapps/axon/k8s-agent/internal/push"
	"github.com/cortexapps/axon/k8s-agent/internal/trim"
	"go.uber.org/zap"
)

// CollectFunc lists the cluster's workloads.
type CollectFunc func(context.Context) ([]collect.Item, error)

// PostFunc sends a gzipped snapshot.
type PostFunc func(context.Context, []byte) error

// Runner takes snapshots. It is safe to call Run concurrently: a run that
// starts while another is in progress is skipped, as the Kotlin agent's
// fixed-delay schedule never overlapped runs either.
type Runner struct {
	mu           sync.Mutex
	collect      CollectFunc
	post         PostFunc
	trim         trim.Options
	fields       map[collect.Kind]*fields.Rules
	cluster      string
	agentVersion string
}

// New returns a Runner. Every manifest gets trimOptions, then its kind's field
// rules, if it has any.
func New(collect CollectFunc, post PostFunc, trimOptions trim.Options, fieldRules map[collect.Kind]*fields.Rules, cluster, agentVersion string) *Runner {
	return &Runner{collect: collect, post: post, trim: trimOptions, fields: fieldRules, cluster: cluster, agentVersion: agentVersion}
}

// Run collects the cluster, trims each manifest, and posts the snapshot.
func (r *Runner) Run(ctx context.Context, logger *zap.Logger) error {
	if !r.mu.TryLock() {
		logger.Warn("Previous snapshot still running; skipping this one")
		return nil
	}
	defer r.mu.Unlock()

	items, err := r.collect(ctx)
	if err != nil {
		return err
	}

	counts := map[collect.Kind]int{}
	entries := make([]push.Entry, 0, len(items))
	for _, item := range items {
		data, err := toMap(item.Object)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", item.Kind, err)
		}
		trim.Apply(data, r.trim)
		data = r.fields[item.Kind].Apply(data)
		entries = append(entries, push.Entry{Type: string(item.Kind), Data: data})
		counts[item.Kind]++
	}

	body, rawLen, err := push.Encode(push.Request{
		Responses:    entries,
		AgentVersion: r.agentVersion,
		Cluster:      r.cluster,
	})
	if err != nil {
		return err
	}

	logger.Info("Pushing services to Cortex",
		zap.Int("deployments", counts[collect.Deployment]),
		zap.Int("statefulSets", counts[collect.StatefulSet]),
		zap.Int("argoRollouts", counts[collect.ArgoRollout]),
		zap.Int("cronJobs", counts[collect.CronJob]),
		zap.Int("jsonBytes", rawLen),
		zap.Int("gzipBytes", len(body)),
	)
	if err := r.post(ctx, body); err != nil {
		logger.Error("Error pushing services to Cortex backend", zap.Error(err))
		return err
	}
	return nil
}

// toMap turns a typed object into the generic JSON tree the trimmer edits.
// Numbers stay json.Number so large integers aren't rounded through float64.
func toMap(obj any) (map[string]any, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

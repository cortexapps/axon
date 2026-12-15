// Package collect lists the workloads the agent reports to Cortex.
//
// Objects are kept as typed k8s.io/api structs. Cortex parses each manifest
// with a Kubernetes client whose models reject fields they don't know, and
// typed structs can only carry the fields of the k8s.io/api version this module
// pins. Keep that version no newer than the Kubernetes version of Cortex's
// client (k8s 1.36 when this was written), or Cortex will refuse manifests.
package collect

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"go.uber.org/zap"
)

// Kind is a workload kind as Cortex names it in the snapshot.
type Kind string

const (
	Deployment  Kind = "DEPLOYMENT"
	StatefulSet Kind = "STATEFUL_SET"
	ArgoRollout Kind = "ARGO_ROLLOUT"
	CronJob     Kind = "CRON_JOB"
)

// DefaultPageSize bounds how many objects one list request returns. Paging
// doesn't change what is collected, only how much the API server sends at once.
const DefaultPageSize = 500

// Item is one workload: its kind and a typed object that marshals to the
// manifest Cortex stores.
type Item struct {
	Kind   Kind
	Object any
}

// Collector lists workloads from the Kubernetes API.
type Collector struct {
	client    kubernetes.Interface
	dynamic   dynamic.Interface
	namespace string
	pageSize  int64
	logger    *zap.Logger
}

// New returns a Collector. An empty namespace lists across all namespaces.
func New(client kubernetes.Interface, dyn dynamic.Interface, namespace string, logger *zap.Logger) *Collector {
	return &Collector{
		client:    client,
		dynamic:   dyn,
		namespace: namespace,
		pageSize:  DefaultPageSize,
		logger:    logger,
	}
}

// Collect lists Deployments, StatefulSets, Argo Rollouts and CronJobs, in that
// order, as the Kotlin agent did.
//
// Like the Kotlin agent, a kind that fails to list is logged and contributes
// nothing, and the snapshot is still built from the rest; a cluster without the
// Argo Rollouts CRD simply has no rollouts. A single rollout that can't be read
// is logged and skipped. The error result is always nil today; it is kept so a
// caller can stop a cycle without changing the signature.
func (c *Collector) Collect(ctx context.Context) ([]Item, error) {
	var items []Item

	deployments, err := listAll(ctx, c.pageSize, func(ctx context.Context, o metav1.ListOptions) ([]appsv1.Deployment, string, error) {
		l, err := c.client.AppsV1().Deployments(c.namespace).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.Continue, nil
	})
	c.logListing("deployments", err)
	for i := range deployments {
		items = append(items, Item{Kind: Deployment, Object: &deployments[i]})
	}

	statefulSets, err := listAll(ctx, c.pageSize, func(ctx context.Context, o metav1.ListOptions) ([]appsv1.StatefulSet, string, error) {
		l, err := c.client.AppsV1().StatefulSets(c.namespace).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.Continue, nil
	})
	c.logListing("stateful sets", err)
	for i := range statefulSets {
		items = append(items, Item{Kind: StatefulSet, Object: &statefulSets[i]})
	}

	rollouts := c.rollouts(ctx)
	for i := range rollouts {
		items = append(items, Item{Kind: ArgoRollout, Object: &rollouts[i]})
	}

	cronJobs, err := listAll(ctx, c.pageSize, func(ctx context.Context, o metav1.ListOptions) ([]batchv1.CronJob, string, error) {
		l, err := c.client.BatchV1().CronJobs(c.namespace).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.Continue, nil
	})
	c.logListing("cron jobs", err)
	for i := range cronJobs {
		items = append(items, Item{Kind: CronJob, Object: &cronJobs[i]})
	}

	return items, nil
}

func (c *Collector) logListing(what string, err error) {
	if err != nil {
		c.logger.Error("Error polling "+what+" from Kubernetes API", zap.Error(err))
		return
	}
	if c.namespace == "" {
		c.logger.Info("Listed " + what + " across all namespaces")
	} else {
		c.logger.Info("Listed "+what+" in namespace", zap.String("namespace", c.namespace))
	}
}

// listAll follows continue tokens until the list is complete. Any page error
// fails the whole listing, so a kind is never reported half-listed.
func listAll[T any](ctx context.Context, pageSize int64, list func(context.Context, metav1.ListOptions) ([]T, string, error)) ([]T, error) {
	var out []T
	opts := metav1.ListOptions{Limit: pageSize}
	for {
		page, next, err := list(ctx, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if next == "" {
			return out, nil
		}
		opts.Continue = next
	}
}

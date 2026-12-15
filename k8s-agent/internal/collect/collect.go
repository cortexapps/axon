// Package collect lists the workloads the agent reports to Cortex.
//
// What it collects is configured (see the config package): which kinds, in
// which namespaces, with which label selector. Which kinds are possible is
// fixed: the four Cortex's snapshot endpoint accepts. Cortex reads each entry's
// type into a closed list and refuses a whole snapshot that holds any other.
//
// Objects are kept as typed k8s.io/api structs. Cortex parses each manifest
// with a Kubernetes client whose models reject fields they don't know, and
// typed structs can only carry the fields of the k8s.io/api version this module
// pins. Keep that version no newer than the Kubernetes version of Cortex's
// client (k8s 1.36 when this was written), or Cortex will refuse manifests.
package collect

import (
	"context"
	"sort"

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

// Order is every kind Cortex accepts, in the order the Kotlin agent sent them.
var Order = []Kind{Deployment, StatefulSet, ArgoRollout, CronJob}

// DefaultPageSize bounds how many objects one list request returns. Paging
// doesn't change what is collected, only how much the API server sends at once.
const DefaultPageSize = 500

// KindSpec says where to collect one kind.
type KindSpec struct {
	Kind Kind
	// Namespaces to list. Empty lists across all namespaces.
	Namespaces []string
	// LabelSelector, when set, is passed to the API server.
	LabelSelector string
}

// Item is one workload: its kind and a typed object that marshals to the
// manifest Cortex stores.
type Item struct {
	Kind   Kind
	Object any
}

// kindSchema is what the agent knows about one kind.
type kindSchema struct {
	// name is used in log messages.
	name string
	// resource is group/version/resource, as the configuration names it.
	resource string
	// protected are the fields Cortex reads; field rules can't remove them.
	protected []string
	list      func(ctx context.Context, c *Collector, namespace string, opts metav1.ListOptions) ([]any, error)
}

// metadataFields are read for every kind: identity and the labels and
// annotations entity mapping works from.
var metadataFields = []string{"metadata.name", "metadata.namespace", "metadata.labels", "metadata.annotations"}

// podTemplateFields are the parts of a pod template Cortex reads.
func podTemplateFields(template string) []string {
	return []string{
		template + ".metadata.labels",
		template + ".spec.{containers,initContainers}[*].{name,image,resources}",
	}
}

var schemas = map[Kind]kindSchema{
	Deployment: {
		name:     "deployments",
		resource: "apps/v1/deployments",
		protected: concat(metadataFields, podTemplateFields("spec.template"), []string{
			"spec.replicas", "spec.selector",
			"status.{replicas,updatedReplicas,readyReplicas,availableReplicas,unavailableReplicas}",
		}),
		list: func(ctx context.Context, c *Collector, ns string, opts metav1.ListOptions) ([]any, error) {
			return listTyped(ctx, opts, func(ctx context.Context, o metav1.ListOptions) ([]appsv1.Deployment, string, error) {
				l, err := c.client.AppsV1().Deployments(ns).List(ctx, o)
				if err != nil {
					return nil, "", err
				}
				return l.Items, l.Continue, nil
			})
		},
	},
	StatefulSet: {
		name:     "stateful sets",
		resource: "apps/v1/statefulsets",
		protected: concat(metadataFields, podTemplateFields("spec.template"), []string{
			"spec.replicas", "spec.selector",
			"status.{replicas,updatedReplicas,readyReplicas,availableReplicas,currentReplicas}",
		}),
		list: func(ctx context.Context, c *Collector, ns string, opts metav1.ListOptions) ([]any, error) {
			return listTyped(ctx, opts, func(ctx context.Context, o metav1.ListOptions) ([]appsv1.StatefulSet, string, error) {
				l, err := c.client.AppsV1().StatefulSets(ns).List(ctx, o)
				if err != nil {
					return nil, "", err
				}
				return l.Items, l.Continue, nil
			})
		},
	},
	ArgoRollout: {
		name:     "argo rollouts",
		resource: "argoproj.io/v1alpha1/rollouts",
		protected: concat(metadataFields, podTemplateFields("spec.template"), []string{
			"spec.replicas", "spec.selector", "spec.workloadRef", "spec.strategy", "status",
		}),
		list: func(ctx context.Context, c *Collector, ns string, opts metav1.ListOptions) ([]any, error) {
			return c.rollouts(ctx, ns, opts)
		},
	},
	CronJob: {
		name:     "cron jobs",
		resource: "batch/v1/cronjobs",
		protected: concat(metadataFields, podTemplateFields("spec.jobTemplate.spec.template"), []string{
			"spec.schedule",
		}),
		list: func(ctx context.Context, c *Collector, ns string, opts metav1.ListOptions) ([]any, error) {
			return listTyped(ctx, opts, func(ctx context.Context, o metav1.ListOptions) ([]batchv1.CronJob, string, error) {
				l, err := c.client.BatchV1().CronJobs(ns).List(ctx, o)
				if err != nil {
					return nil, "", err
				}
				return l.Items, l.Continue, nil
			})
		},
	},
}

// Known reports whether Cortex accepts kind k.
func Known(k Kind) bool {
	_, ok := schemas[k]
	return ok
}

// Resource returns the group/version/resource the agent lists for k.
func Resource(k Kind) string { return schemas[k].resource }

// Protected returns the fields Cortex reads for k.
func Protected(k Kind) []string { return append([]string{}, schemas[k].protected...) }

// Collector lists workloads from the Kubernetes API.
type Collector struct {
	client   kubernetes.Interface
	dynamic  dynamic.Interface
	specs    []KindSpec
	pageSize int64
	logger   *zap.Logger
}

// New returns a Collector for specs. Kinds are listed in Order whatever the
// order of specs; a kind not in specs isn't listed.
func New(client kubernetes.Interface, dyn dynamic.Interface, specs []KindSpec, logger *zap.Logger) *Collector {
	ordered := append([]KindSpec{}, specs...)
	rank := map[Kind]int{}
	for i, k := range Order {
		rank[k] = i
	}
	sort.SliceStable(ordered, func(i, j int) bool { return rank[ordered[i].Kind] < rank[ordered[j].Kind] })
	return &Collector{
		client:   client,
		dynamic:  dyn,
		specs:    ordered,
		pageSize: DefaultPageSize,
		logger:   logger,
	}
}

// Collect lists every configured kind.
//
// Like the Kotlin agent, a kind that fails to list is logged and contributes
// nothing, and the snapshot is still built from the rest; a cluster without the
// Argo Rollouts CRD simply has no rollouts. A single rollout that can't be read
// is logged and skipped. The error result is always nil today; it is kept so a
// caller can stop a cycle without changing the signature.
func (c *Collector) Collect(ctx context.Context) ([]Item, error) {
	var items []Item
	for _, spec := range c.specs {
		objects := c.listKind(ctx, spec)
		for _, o := range objects {
			items = append(items, Item{Kind: spec.Kind, Object: o})
		}
	}
	return items, nil
}

// listKind lists one kind across its namespaces. A failure in any namespace
// drops the whole kind, so a kind is never reported half-listed.
func (c *Collector) listKind(ctx context.Context, spec KindSpec) []any {
	s := schemas[spec.Kind]
	namespaces := spec.Namespaces
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}
	opts := metav1.ListOptions{Limit: c.pageSize, LabelSelector: spec.LabelSelector}

	var out []any
	for _, ns := range namespaces {
		objects, err := s.list(ctx, c, ns, opts)
		if err != nil {
			c.logger.Error("Error polling "+s.name+" from Kubernetes API", zap.String("namespace", ns), zap.Error(err))
			return nil
		}
		out = append(out, objects...)
	}
	if len(spec.Namespaces) == 0 {
		c.logger.Info("Listed "+s.name+" across all namespaces", zap.Int("count", len(out)))
	} else {
		c.logger.Info("Listed "+s.name+" in namespaces", zap.Strings("namespaces", spec.Namespaces), zap.Int("count", len(out)))
	}
	return out
}

// listTyped lists all pages of a typed list and returns pointers to the items.
func listTyped[T any](ctx context.Context, opts metav1.ListOptions, list func(context.Context, metav1.ListOptions) ([]T, string, error)) ([]any, error) {
	items, err := listAll(ctx, opts, list)
	if err != nil {
		return nil, err
	}
	out := make([]any, len(items))
	for i := range items {
		out[i] = &items[i]
	}
	return out, nil
}

// listAll follows continue tokens until the list is complete. Any page error
// fails the whole listing.
func listAll[T any](ctx context.Context, opts metav1.ListOptions, list func(context.Context, metav1.ListOptions) ([]T, string, error)) ([]T, error) {
	var out []T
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

func concat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

package collect

import (
	"bytes"
	"context"
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"go.uber.org/zap"
)

// RolloutGVR is the Argo Rollouts custom resource.
var RolloutGVR = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}

// Rollout is the part of an Argo Rollout the agent sends: the same fields, in
// the same shape, as the Kotlin agent's ArgoRollout model, which is also the
// shape Cortex parses. Decoding a rollout into it drops every other field, and
// the nested Kubernetes types drop fields their k8s.io/api version doesn't know.
//
// Two quirks of the Kotlin agent's serializer are kept on purpose: paused and
// autoPromotionEnabled are always written (false when absent), because they
// were primitive booleans; and maxSurge/maxUnavailable are strings, because
// that model typed them as strings even when the rollout says a number.
type Rollout struct {
	APIVersion string            `json:"apiVersion,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Metadata   metav1.ObjectMeta `json:"metadata"`
	Spec       RolloutSpec       `json:"spec"`
	Status     *RolloutStatus    `json:"status,omitempty"`
}

type RolloutSpec struct {
	Replicas             *json.Number            `json:"replicas,omitempty"`
	Selector             *metav1.LabelSelector   `json:"selector,omitempty"`
	Template             *corev1.PodTemplateSpec `json:"template,omitempty"`
	Strategy             *RolloutStrategy        `json:"strategy,omitempty"`
	WorkloadRef          *WorkloadRef            `json:"workloadRef,omitempty"`
	MinReadySeconds      *int32                  `json:"minReadySeconds,omitempty"`
	RevisionHistoryLimit *int32                  `json:"revisionHistoryLimit,omitempty"`
	Paused               bool                    `json:"paused"`
}

// WorkloadRef points a rollout at a Deployment that holds its pod template.
// Cortex uses it to find the rollout's containers.
type WorkloadRef struct {
	APIVersion string  `json:"apiVersion,omitempty"`
	Kind       string  `json:"kind,omitempty"`
	Name       string  `json:"name,omitempty"`
	ScaleDown  *string `json:"scaleDown,omitempty"`
}

type RolloutStrategy struct {
	Canary    *CanaryStrategy    `json:"canary,omitempty"`
	BlueGreen *BlueGreenStrategy `json:"blueGreen,omitempty"`
}

type CanaryStrategy struct {
	CanaryService  string         `json:"canaryService,omitempty"`
	CanaryMetadata map[string]any `json:"canaryMetadata,omitempty"`
	StableService  string         `json:"stableService,omitempty"`
	StableMetadata map[string]any `json:"stableMetadata,omitempty"`
	MaxSurge       *StringValue   `json:"maxSurge,omitempty"`
	MaxUnavailable *StringValue   `json:"maxUnavailable,omitempty"`
}

type BlueGreenStrategy struct {
	ActiveService        string `json:"activeService,omitempty"`
	PreviewService       string `json:"previewService,omitempty"`
	PreviewReplicaCount  *int32 `json:"previewReplicaCount,omitempty"`
	AutoPromotionEnabled bool   `json:"autoPromotionEnabled"`
}

type RolloutStatus struct {
	Replicas          *int32 `json:"replicas,omitempty"`
	UpdatedReplicas   *int32 `json:"updatedReplicas,omitempty"`
	ReadyReplicas     *int32 `json:"readyReplicas,omitempty"`
	AvailableReplicas *int32 `json:"availableReplicas,omitempty"`
}

// StringValue is a string field that also accepts a JSON number or boolean and
// keeps its literal text ("25%", 1 → "1"), as the Kotlin model's String did.
type StringValue string

func (s *StringValue) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = StringValue(v)
		return nil
	}
	*s = StringValue(b)
	return nil
}

// rollouts lists Argo Rollouts in one namespace ("" for all) and returns them
// as *Rollout. A failed list, including a cluster without the CRD, is returned
// as an error, which the caller logs and treats as no rollouts. A rollout that
// lists but can't be decoded is logged and skipped: Go's decoder is stricter
// than the Gson one the Kotlin agent used (it refuses, say, a quoted number
// where an integer belongs, which Argo's CRD schema doesn't always prevent), so
// one odd rollout must not keep the rest of the cluster from reporting.
func (c *Collector) rollouts(ctx context.Context, namespace string, opts metav1.ListOptions) ([]any, error) {
	items, err := listAll(ctx, opts, func(ctx context.Context, o metav1.ListOptions) ([]unstructured.Unstructured, string, error) {
		l, err := c.dynamic.Resource(RolloutGVR).Namespace(namespace).List(ctx, o)
		if err != nil {
			return nil, "", err
		}
		return l.Items, l.GetContinue(), nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]any, 0, len(items))
	for i := range items {
		r, err := decodeRollout(items[i].Object)
		if err != nil {
			c.logger.Error("Skipping an argo rollout that can't be read",
				zap.String("namespace", items[i].GetNamespace()),
				zap.String("name", items[i].GetName()),
				zap.Error(err))
			continue
		}
		out = append(out, &r)
	}
	return out, nil
}

func decodeRollout(obj map[string]any) (Rollout, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return Rollout{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var r Rollout
	if err := dec.Decode(&r); err != nil {
		return Rollout{}, err
	}
	return r, nil
}

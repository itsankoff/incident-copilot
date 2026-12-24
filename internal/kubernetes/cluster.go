package kubernetes

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"

	"github.com/itsankoff/incident-copilot/internal/evidence"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

const (
	kindNode = "Node"
	// kindCluster is no Kubernetes kind: it stands for everything that lives
	// in no namespace, and only events reads it.
	kindCluster = "Cluster"
)

// ClusterKinds are the kinds without a namespace the tools read (ADR 0002 D7):
// a Node's state and events, and the Cluster's events.
var ClusterKinds = []string{kindNode, kindCluster}

func nodeState(ctx context.Context, c clientset.Interface, t signal.Target) (any, error) {
	if t.Kind != kindNode {
		return nil, fmt.Errorf("unsupported kind %q without a namespace", t.Kind)
	}
	n, err := c.CoreV1().Nodes().Get(ctx, t.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"unschedulable": n.Spec.Unschedulable, "taints": n.Spec.Taints, "conditions": n.Status.Conditions,
		"capacity": n.Status.Capacity, "allocatable": n.Status.Allocatable, "nodeInfo": n.Status.NodeInfo,
	}, nil
}

// clusterEvents returns the events about Node t, or for a Cluster every event
// about an object without a namespace. Kubernetes keeps those events in the
// default namespace, so events about default's own objects are left out.
func clusterEvents(ctx context.Context, c clientset.Interface, q evidence.Query) (any, error) {
	t := q.Target
	if t.Kind != kindNode && t.Kind != kindCluster {
		return nil, fmt.Errorf("unsupported kind %q without a namespace", t.Kind)
	}
	list, err := c.CoreV1().Events(metav1.NamespaceDefault).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return records(list.Items, q.Window, func(o corev1.ObjectReference) bool {
		return o.Namespace == "" && (t.Kind == kindCluster || o.Kind == kindNode && o.Name == t.Name)
	}), nil
}

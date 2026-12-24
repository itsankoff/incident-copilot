package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/itsankoff/incident-copilot/internal/action"
	"github.com/itsankoff/incident-copilot/internal/executor"
	"github.com/itsankoff/incident-copilot/internal/redact"
	"github.com/itsankoff/incident-copilot/internal/signal"
)

// InClusterActions returns the Actions, acting with the pod's ServiceAccount.
func InClusterActions() ([]executor.Action, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 30 * time.Second // a dead API server must not hang a step
	c, err := clientset.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return ExecutorActions(c), nil
}

// ExecutorActions returns the Actions declared by Actions, acting through c.
func ExecutorActions(c clientset.Interface) []executor.Action {
	return []executor.Action{rollbackDeployment{c}}
}

type rollbackDeployment struct{ c clientset.Interface }

func (rollbackDeployment) Declaration() action.Declaration { return RollbackDeployment }

// Prepare finds the revision to return to. Like kubectl rollout undo, it
// restores that ReplicaSet's pod template and the annotations that describe
// the revision, such as kubernetes.io/change-cause.
func (a rollbackDeployment) Prepare(ctx context.Context, t signal.Target, args json.RawMessage, version string) (executor.Change, error) {
	var in struct {
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("args: %w", err)
	}
	d, err := a.c.AppsV1().Deployments(t.Namespace).Get(ctx, t.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if v := targetVersion(d); version != "" && v != version {
		return nil, fmt.Errorf("%w: its version is %s, not the expected %s", executor.ErrTargetChanged, v, version)
	}
	// Until the Deployment controller has seen the latest spec, the revision
	// annotation names the one before it, and a paused Deployment gets no new
	// revision and no rollout at all.
	if d.Spec.Paused {
		return nil, errors.New("the Deployment is paused, so nothing would roll out")
	}
	if d.Status.ObservedGeneration < d.Generation {
		return nil, errors.New("the Deployment controller has not processed the latest change yet, so the current revision is unknown")
	}
	current, err := strconv.ParseInt(d.Annotations[revisionAnnotation], 10, 64)
	if err != nil {
		return nil, errors.New("the Deployment names no current revision")
	}

	list, err := a.c.AppsV1().ReplicaSets(t.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var previous *appsv1.ReplicaSet
	var previousRevision int64
	owned := false
	for i := range list.Items {
		rs := &list.Items[i]
		rev, err := strconv.ParseInt(rs.Annotations[revisionAnnotation], 10, 64)
		if err != nil || !metav1.IsControlledBy(rs, d) {
			continue
		}
		owned = owned || rev == in.Revision
		if rev < current && rev > previousRevision {
			previous, previousRevision = rs, rev
		}
	}
	switch {
	case previous == nil:
		return nil, fmt.Errorf("previous_revision_exists: the Deployment has no revision before %d", current)
	case !owned:
		return nil, fmt.Errorf("revision_is_one_back: revision %d does not belong to the Target", in.Revision)
	case in.Revision != previousRevision:
		return nil, fmt.Errorf("revision_is_one_back: revision %d is not one back from %d, which is %d", in.Revision, current, previousRevision)
	}

	template := previous.Spec.Template.DeepCopy()
	delete(template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	annotations := map[string]string{}
	for k, v := range previous.Annotations {
		if !notOfARevision[k] {
			annotations[k] = v
		}
	}
	for k, v := range d.Annotations {
		if notOfARevision[k] {
			annotations[k] = v
		}
	}
	// The tests make the API server refuse the patch if the Target is no
	// longer the one read above. Unlike a resourceVersion, they let through
	// status updates, which a crash-looping Deployment gets all the time.
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": d.UID},
		{"op": "test", "path": "/metadata/generation", "value": d.Generation},
		{"op": "test", "path": "/metadata/annotations", "value": d.Annotations},
		{"op": "replace", "path": "/metadata/annotations", "value": annotations},
		{"op": "replace", "path": "/spec/template", "value": template},
	})
	if err != nil {
		return nil, err
	}
	return &rollback{c: a.c, d: d, patch: patch}, nil
}

// notOfARevision are the annotations that belong to the Deployment or one
// ReplicaSet, not to a revision. kubectl rollout undo leaves the same ones.
var notOfARevision = map[string]bool{
	"kubectl.kubernetes.io/last-applied-configuration": true,
	revisionAnnotation:                          true,
	"deployment.kubernetes.io/revision-history": true,
	"deployment.kubernetes.io/desired-replicas": true,
	"deployment.kubernetes.io/max-replicas":     true,
	"deprecated.deployment.rollback.to":         true,
}

// targetVersion is a Deployment's Target version (ADR 0002 D6).
func targetVersion(d *appsv1.Deployment) string { return strconv.FormatInt(d.Generation, 10) }

// rollback is one rollback, worked out against d.
type rollback struct {
	c       clientset.Interface
	d       *appsv1.Deployment
	patch   []byte
	applied int64 // the generation Apply left
}

func (r *rollback) send(ctx context.Context, opts metav1.PatchOptions) (*appsv1.Deployment, error) {
	deployments := r.c.AppsV1().Deployments(r.d.Namespace)
	after, err := deployments.Patch(ctx, r.d.Name, types.JSONPatchType, r.patch, opts)
	if err == nil {
		return after, nil
	}
	// The API server does not say which test failed.
	if now, getErr := deployments.Get(ctx, r.d.Name, metav1.GetOptions{}); getErr == nil && (now.UID != r.d.UID || now.Generation != r.d.Generation) {
		return nil, fmt.Errorf("%w: its version is %s, not the expected %s", executor.ErrTargetChanged, targetVersion(now), targetVersion(r.d))
	}
	return nil, err
}

func (r *rollback) Preview(ctx context.Context) (action.Preview, error) {
	after, err := r.send(ctx, metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil {
		return action.Preview{}, err
	}
	return action.Preview{TargetVersion: targetVersion(r.d), Fields: changedFields(r.d, after)}, nil
}

func (r *rollback) Apply(ctx context.Context) (string, error) {
	after, err := r.send(ctx, metav1.PatchOptions{})
	if err != nil {
		return "", err
	}
	r.applied = after.Generation
	return targetVersion(after), nil
}

const pollEvery = 2 * time.Second

// Check is rollout_complete, as kubectl rollout status defines it. It does not
// stop at the ProgressDeadlineExceeded condition, which the rollout being
// undone can leave behind.
func (r *rollback) Check(ctx context.Context) error {
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	last := "the rollout was never read"
	for {
		d, err := r.c.AppsV1().Deployments(r.d.Namespace).Get(ctx, r.d.Name, metav1.GetOptions{})
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("%w; last seen: %s", ctx.Err(), last)
		case err != nil: // may pass before the timeout
			last = err.Error()
		case d.UID != r.d.UID || d.Generation != r.applied:
			return fmt.Errorf("%w during its rollout: its version is %s, and the step left %d", executor.ErrTargetChanged, targetVersion(d), r.applied)
		default:
			want := int32(1)
			if d.Spec.Replicas != nil {
				want = *d.Spec.Replicas
			}
			s := d.Status
			if s.ObservedGeneration >= r.applied && s.UpdatedReplicas == want && s.Replicas == want && s.AvailableReplicas == want {
				return nil
			}
			last = fmt.Sprintf("%d replicas wanted, %d updated, %d available, %d in total", want, s.UpdatedReplicas, s.AvailableReplicas, s.Replicas)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w; last seen: %s", ctx.Err(), last)
		case <-tick.C:
		}
	}
}

// changedFields is every field of the annotations and spec that differs, with
// secrets redacted. A changed secret is still listed.
func changedFields(before, after *appsv1.Deployment) []action.FieldChange {
	b, a := desired(before), desired(after)
	return diff(nil, "", decode(b), decode(a), decode(redact.JSON(b)), decode(redact.JSON(a)))
}

// desired is the part of a Deployment that an Action can change.
func desired(d *appsv1.Deployment) json.RawMessage {
	b, _ := json.Marshal(map[string]any{ // API types always marshal
		"metadata": map[string]any{"annotations": d.Annotations}, "spec": d.Spec,
	})
	return b
}

func decode(raw json.RawMessage) (v any) {
	_ = json.Unmarshal(raw, &v) // just marshalled
	return v
}

// diff appends the smallest fields where before and after differ, in path
// order. shownBefore and shownAfter are the same values, redacted. Lists of
// different lengths differ as a whole.
func diff(out []action.FieldChange, path string, before, after, shownBefore, shownAfter any) []action.FieldChange {
	if reflect.DeepEqual(before, after) {
		return out
	}
	switch b := before.(type) {
	case map[string]any:
		a, ok := after.(map[string]any)
		if !ok {
			break
		}
		sb, sa := shownBefore.(map[string]any), shownAfter.(map[string]any)
		keys := maps.Clone(b)
		maps.Copy(keys, a)
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			out = diff(out, path+"/"+pointerEscape.Replace(k), b[k], a[k], sb[k], sa[k])
		}
		return out
	case []any:
		a, ok := after.([]any)
		if !ok || len(a) != len(b) {
			break
		}
		sb, sa := shownBefore.([]any), shownAfter.([]any)
		for i := range b {
			out = diff(out, path+"/"+strconv.Itoa(i), b[i], a[i], sb[i], sa[i])
		}
		return out
	}
	return append(out, action.FieldChange{Path: path, Before: shown(shownBefore), After: shown(shownAfter)})
}

var pointerEscape = strings.NewReplacer("~", "~0", "/", "~1")

func shown(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v) // just decoded
	return b
}

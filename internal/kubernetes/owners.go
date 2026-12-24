package kubernetes

import (
	"context"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"

	"github.com/itsankoff/incident-copilot/internal/signal"
)

const maxOwners = 10 // owner chains longer than this are cut

// owners resolves the Target of what a Detector finds in location, reading
// owners through meta with api's discovery.
type owners struct {
	api       clientset.Interface
	meta      metadata.Interface
	location  string
	resources map[string]*metav1.APIResourceList // by apiVersion
}

// target follows the controller owners of o, a kind, to the top one, whatever
// its kind; an object with no owner is its own Target. An owner the Sensor
// cannot read (a kind the API does not serve it, a read it may not make, or an
// owner already gone) is the top owner known. A cluster-scoped owner, such as
// the Node of a static Pod, is no workload and is not followed.
func (w *owners) target(ctx context.Context, kind string, o metav1.Object) (signal.Target, error) {
	t := signal.Target{Platform: "kubernetes", Location: w.location, Namespace: o.GetNamespace(), Kind: kind, Name: o.GetName()}
	ref := metav1.GetControllerOfNoCopy(o)
	for range maxOwners {
		if ref == nil {
			break
		}
		res, err := w.resource(ref.APIVersion, ref.Kind)
		if err != nil {
			return t, err
		}
		if res != nil && !res.Namespaced {
			return t, nil
		}
		t.Kind, t.Name = ref.Kind, ref.Name
		if res == nil {
			return t, nil
		}
		gv, _ := schema.ParseGroupVersion(ref.APIVersion) // discovery served it, so it parses
		owner, err := w.meta.Resource(gv.WithResource(res.Name)).Namespace(o.GetNamespace()).Get(ctx, ref.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return t, nil
		}
		if err != nil {
			return t, err
		}
		ref = metav1.GetControllerOfNoCopy(owner)
	}
	return t, nil
}

// resource is the API resource serving kind in apiVersion, or nil if none.
func (w *owners) resource(apiVersion, kind string) (*metav1.APIResource, error) {
	list, ok := w.resources[apiVersion]
	if !ok {
		var err error
		list, err = w.api.Discovery().ServerResourcesForGroupVersion(apiVersion)
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		w.resources[apiVersion] = list
	}
	for i, r := range list.APIResources {
		if r.Kind == kind && !strings.Contains(r.Name, "/") { // not a subresource
			return &list.APIResources[i], nil
		}
	}
	return nil, nil
}

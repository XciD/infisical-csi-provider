package kube

import (
	"context"
	"fmt"
	"log"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// PodStatusResource is the driver's SecretProviderClassPodStatus, in which it records, after every
// successful mount, the object versions the provider returned.
var PodStatusResource = schema.GroupVersionResource{
	Group:    "secrets-store.csi.x-k8s.io",
	Version:  "v1",
	Resource: "secretproviderclasspodstatuses",
}

// podStatusNodeLabel is set by the driver on every SecretProviderClassPodStatus to the node it
// mounted on.
const podStatusNodeLabel = "internal.secrets-store.csi.k8s.io/node-name"

// ObjectVersions reads the object versions the driver recorded for a mount.
//
// The driver only hands the provider its previous versions from the rotation reconciler; a kubelet
// republish sends none. The record it keeps in the API server is the same data, and survives a
// provider restart.
type ObjectVersions struct {
	client   dynamic.Interface
	nodeName string
	ctx      context.Context

	// The watch starts on first use, so installs with no class asking for it never open one.
	start  sync.Once
	lister cache.GenericLister
}

// NewObjectVersions reads records from a watch of the ones labelled with nodeName, or from the API
// server when nodeName is empty. The watch lives until ctx is done.
func NewObjectVersions(ctx context.Context, client dynamic.Interface, nodeName string) *ObjectVersions {
	return &ObjectVersions{client: client, nodeName: nodeName, ctx: ctx}
}

func (o *ObjectVersions) watch() cache.GenericLister {
	o.start.Do(func() {
		if o.nodeName == "" {
			return
		}
		factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(o.client, 0, metav1.NamespaceAll,
			func(opts *metav1.ListOptions) {
				opts.LabelSelector = podStatusNodeLabel + "=" + o.nodeName
			})
		o.lister = factory.ForResource(PodStatusResource).Lister()
		factory.Start(o.ctx.Done())
		log.Printf("watching %s on node %s", PodStatusResource.Resource, o.nodeName)
	})
	return o.lister
}

// Get returns the versions recorded for the volume at targetPath of the pod, and false when there is
// no record for it.
//
// A record belonging to an earlier pod of the same name, or to another volume of this pod using the
// same class (the driver keys records by pod and class only), is no record: answering with it would
// compare this mount against something it never received.
func (o *ObjectVersions) Get(ctx context.Context, namespace, pod, podUID, class, targetPath string) (map[string]string, bool, error) {
	name := pod + "-" + namespace + "-" + class

	if lister := o.watch(); lister != nil {
		obj, err := lister.ByNamespace(namespace).Get(name)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, false, fmt.Errorf("pod status watch is unhealthy: %w", err)
		}
		if u, isUnstructured := obj.(*unstructured.Unstructured); err == nil && isUnstructured {
			if versions, ok := recordFor(u, podUID, targetPath); ok {
				return versions, true, nil
			}
		}
	}

	u, err := o.client.Resource(PodStatusResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("unable to read %s %s/%s: %w", PodStatusResource.Resource, namespace, name, err)
	}
	versions, ok := recordFor(u, podUID, targetPath)
	return versions, ok, nil
}

func recordFor(u *unstructured.Unstructured, podUID, targetPath string) (map[string]string, bool) {
	if podUID != "" {
		owned := false
		for _, ref := range u.GetOwnerReferences() {
			if ref.Kind == "Pod" && string(ref.UID) == podUID {
				owned = true
				break
			}
		}
		if !owned {
			return nil, false
		}
	}
	if recorded, _, _ := unstructured.NestedString(u.Object, "status", "targetPath"); targetPath != "" && recorded != targetPath {
		return nil, false
	}

	objects, _, _ := unstructured.NestedSlice(u.Object, "status", "objects")
	versions := make(map[string]string, len(objects))
	for _, raw := range objects {
		object, isMap := raw.(map[string]interface{})
		if !isMap {
			continue
		}
		id, _ := object["id"].(string)
		version, _ := object["version"].(string)
		versions[id] = version
	}
	return versions, true
}

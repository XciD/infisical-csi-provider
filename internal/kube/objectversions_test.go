package kube

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

const statusTarget = "/var/lib/kubelet/pods/pod-uid/volumes/kubernetes.io~csi/secrets/mount"

func podStatus(ownerUID, targetPath string, objects map[string]string) *unstructured.Unstructured {
	list := make([]interface{}, 0, len(objects))
	for id, version := range objects {
		list = append(list, map[string]interface{}{"id": id, "version": version})
	}
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"status": map[string]interface{}{"targetPath": targetPath, "objects": list},
	}}
	u.SetAPIVersion("secrets-store.csi.x-k8s.io/v1")
	u.SetKind("SecretProviderClassPodStatus")
	u.SetNamespace("ns")
	u.SetName("a-pod-ns-a-class")
	u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "a-pod", UID: apitypes.UID(ownerUID)}})
	return u
}

func dynamicClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{PodStatusResource: "SecretProviderClassPodStatusList"}, objects...)
}

func TestObjectVersionsFromTheApiServer(t *testing.T) {
	recorded := map[string]string{"A": "id-A-/-A-1"}
	cases := map[string]struct {
		status *unstructured.Unstructured
		want   bool
		wantA  string
	}{
		"matching record":     {podStatus("pod-uid", statusTarget, recorded), true, "id-A-/-A-1"},
		"earlier pod":         {podStatus("old-uid", statusTarget, recorded), false, ""},
		"other volume":        {podStatus("pod-uid", "/elsewhere", recorded), false, ""},
		"no record":           {nil, false, ""},
		"record, no versions": {podStatus("pod-uid", statusTarget, nil), true, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			objects := []runtime.Object{}
			if tc.status != nil {
				objects = append(objects, tc.status)
			}
			o := NewObjectVersions(context.Background(), dynamicClient(objects...), "")

			got, ok, err := o.Get(context.Background(), "ns", "a-pod", "pod-uid", "a-class", statusTarget)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if ok != tc.want {
				t.Fatalf("ok = %v, want %v", ok, tc.want)
			}
			if got["A"] != tc.wantA {
				t.Errorf("versions = %v, want A = %q", got, tc.wantA)
			}
		})
	}
}

func TestObjectVersionsPreferTheWatch(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(podStatus("pod-uid", statusTarget, map[string]string{"A": "cached"})); err != nil {
		t.Fatal(err)
	}
	// The API server holds nothing, so an answer can only come from the watch.
	o := NewObjectVersions(context.Background(), dynamicClient(), "node")
	o.start.Do(func() {})
	o.lister = cache.NewGenericLister(indexer, PodStatusResource.GroupResource())

	got, ok, err := o.Get(context.Background(), "ns", "a-pod", "pod-uid", "a-class", statusTarget)
	if err != nil || !ok || got["A"] != "cached" {
		t.Fatalf("Get = %v, %v, %v; want the cached record", got, ok, err)
	}
}

// A record left by an earlier pod of the same name must not answer for this one.
func TestStaleWatchedRecordFallsBackToTheApiServer(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(podStatus("old-uid", statusTarget, map[string]string{"A": "stale"})); err != nil {
		t.Fatal(err)
	}
	o := NewObjectVersions(context.Background(),
		dynamicClient(podStatus("pod-uid", statusTarget, map[string]string{"A": "fresh"})), "node")
	o.start.Do(func() {})
	o.lister = cache.NewGenericLister(indexer, PodStatusResource.GroupResource())

	got, ok, err := o.Get(context.Background(), "ns", "a-pod", "pod-uid", "a-class", statusTarget)
	if err != nil || !ok || got["A"] != "fresh" {
		t.Fatalf("Get = %v, %v, %v; want the record from the API server", got, ok, err)
	}
}

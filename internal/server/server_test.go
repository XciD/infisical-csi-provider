package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/infisical/infisical-csi-provider/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	pb "sigs.k8s.io/secrets-store-csi-driver/provider/v1alpha1"
)

func TestMountErrorIsCountedPerPod(t *testing.T) {
	attributes, err := json.Marshal(map[string]string{
		"authMethod":                       "aws",
		"csi.storage.k8s.io/pod.name":      "a-pod",
		"csi.storage.k8s.io/pod.namespace": "ns",
	})
	if err != nil {
		t.Fatal(err)
	}
	counter := metrics.MountErrors.WithLabelValues("ns", "a-pod")
	before := testutil.ToFloat64(counter)

	s := &Server{HostUrl: "https://infisical.example"}
	if _, err := s.Mount(context.Background(), &pb.MountRequest{Attributes: string(attributes), Permission: "420"}); err == nil {
		t.Fatal("expected the mount to fail without an identity")
	}

	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Errorf("mount errors for ns/a-pod increased by %v, want 1", got)
	}
}

func TestMalformedAttributesAreStillCounted(t *testing.T) {
	counter := metrics.MountErrors.WithLabelValues("", "")
	before := testutil.ToFloat64(counter)

	s := &Server{}
	if _, err := s.Mount(context.Background(), &pb.MountRequest{Attributes: "not json"}); err == nil {
		t.Fatal("expected the mount to fail")
	}

	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Errorf("mount errors increased by %v, want 1", got)
	}
}

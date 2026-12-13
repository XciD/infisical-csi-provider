package server

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/infisical/infisical-csi-provider/internal/config"
	"github.com/infisical/infisical-csi-provider/internal/metrics"
	"github.com/infisical/infisical-csi-provider/internal/provider"
	"github.com/infisical/infisical-csi-provider/internal/version"
	"github.com/infisical/infisical-csi-provider/internal/window"
	pb "sigs.k8s.io/secrets-store-csi-driver/provider/v1alpha1"
)

var _ pb.CSIDriverProviderServer = (*Server)(nil)

// Server implements the secrets-store-csi-driver provider gRPC service interface.
type Server struct {
	HostUrl string
	// Pods reads pod status to evaluate the read window, from a watch rather than a request per
	// mount: the rotation reconciler calls Mount for every pod on every poll.
	Pods window.PodSource
	// Versions reads the driver's record of what each mount last received, and Listings caches the
	// listings change checks compare it with. Both only serve classes with a reopenDuration, and either
	// may be nil.
	Versions provider.VersionSource
	Listings *provider.ListingCache
}

func (s *Server) Version(context.Context, *pb.VersionRequest) (*pb.VersionResponse, error) {
	return &pb.VersionResponse{
		Version:        "v1alpha1",
		RuntimeName:    "infisical-csi-provider",
		RuntimeVersion: version.BuildVersion,
	}, nil
}

func (s *Server) Mount(ctx context.Context, req *pb.MountRequest) (*pb.MountResponse, error) {
	resp, err := s.mount(ctx, req)
	if err != nil {
		namespace, pod := podOf(req.Attributes)
		metrics.MountErrors.WithLabelValues(namespace, pod).Inc()
	}
	return resp, err
}

func (s *Server) mount(ctx context.Context, req *pb.MountRequest) (*pb.MountResponse, error) {
	cfg, err := config.Parse(ctx, req.Attributes, req.TargetPath, req.Permission, s.HostUrl)
	if err != nil {
		return nil, err
	}

	if len(req.CurrentObjectVersion) > 0 {
		cfg.CurrentObjectVersions = make(map[string]string, len(req.CurrentObjectVersion))
		for _, v := range req.CurrentObjectVersion {
			cfg.CurrentObjectVersions[v.Id] = v.Version
		}
	}

	provider := provider.NewProvider(s.Pods, s.Versions, s.Listings)
	resp, err := provider.HandleMountRequest(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("error making mount request: %w", err)
	}
	return resp, nil
}

// podOf reads the pod from the raw attributes rather than a parsed config, so a mount that failed to
// parse is still attributed to its pod.
func podOf(attributes string) (namespace, name string) {
	var params map[string]string
	_ = json.Unmarshal([]byte(attributes), &params)
	return params["csi.storage.k8s.io/pod.namespace"], params["csi.storage.k8s.io/pod.name"]
}

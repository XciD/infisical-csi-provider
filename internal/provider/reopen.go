package provider

import (
	"context"
	"log"
	"maps"
	"sort"
	"strconv"
	"time"

	infisical "github.com/infisical/go-sdk"
	"github.com/infisical/go-sdk/packages/models"
	"github.com/infisical/infisical-csi-provider/internal/config"
	"github.com/infisical/infisical-csi-provider/internal/metrics"
	pb "sigs.k8s.io/secrets-store-csi-driver/provider/v1alpha1"
)

// Reopening a closed window on change.
//
// The provider keeps no state of its own. What a pod last received is the list of object versions
// returned on the previous mount, which the driver records and the provider reads back (see
// VersionSource). With a reopenDuration, every response carries:
//
//   - one entry per delivered file, its id the file name and its version the secret's fingerprint
//     (id and version number in Infisical, never anything derived from the value). While the window
//     is closed these entries keep naming what was last delivered, folder keys included even though
//     their files are not served, which the driver accepts: it only writes the files of a response
//     and stores its versions as given.
//   - one reopenStateID entry: "0" when no reopen is in progress, otherwise the unix time the current
//     reopen started. Its id starts with "..", which the driver refuses as a file name, so it cannot
//     collide with a real file. Its presence is also what marks the other entries as a baseline.
//
// While the start window is closed, each mount compares the fingerprints Infisical reports now with
// the delivered ones. A difference reopens the window: the secrets are served again, and the reopen
// lasts reopenDuration from the latest difference, so a change made during a reopen restarts it.
const reopenStateID = "..infisical-reopened-at"

// VersionSource returns the object versions the driver recorded for a mount after its last successful
// Mount, and false when it holds none for this pod and volume. Implemented by internal/kube.
type VersionSource interface {
	Get(ctx context.Context, namespace, pod, podUID, class, targetPath string) (map[string]string, bool, error)
}

func reopenState(startedAt time.Time) *pb.ObjectVersion {
	version := "0"
	if !startedAt.IsZero() {
		version = strconv.FormatInt(startedAt.Unix(), 10)
	}
	return &pb.ObjectVersion{Id: reopenStateID, Version: version}
}

// closedWindowResponse answers a mount whose start window is closed, for a class with a
// reopenDuration.
//
// No failure here fails the mount: a failed remount leaves whatever files were written last in place,
// which after a reopen would be the secrets themselves. A failed check serves the closed response
// instead, keeps the previous versions so that the change is still detected once a check succeeds, and
// is counted.
func (p *Provider) closedWindowResponse(ctx context.Context, cfg config.Config) *pb.MountResponse {
	namespace, pod := cfg.Parameters.PodInfo.Namespace, cfg.Parameters.PodInfo.Name

	previous, err := p.previousVersions(ctx, cfg)
	if err != nil {
		// Nothing to keep: the next check that can read them adopts the current versions as is.
		p.changeCheckFailed(cfg, "reading the versions last mounted", err)
		return emptyResponse(cfg)
	}

	current, err := p.currentFingerprints(ctx, cfg)
	if err != nil {
		p.changeCheckFailed(cfg, "checking Infisical for changes", err)
		return keepVersions(cfg, previous)
	}

	delivered, reopenedAt, known := parseDelivered(previous)
	if !known {
		// Mounted by a provider without change checks, or before the class asked for them. Whatever the
		// pod holds cannot be compared, and reopening every such pod at once on upgrade would be worse
		// than missing a change made before it, so the current state becomes the baseline.
		log.Printf("read window closed for pod %s/%s, no baseline yet, adopting current versions", namespace, pod)
		return closedResponse(cfg, current)
	}

	now := p.now()
	reopened := !reopenedAt.IsZero() && now.Before(reopenedAt.Add(cfg.Parameters.ReopenDuration))
	if maps.Equal(delivered, current) && !reopened {
		log.Printf("read window closed for pod %s/%s, no change, serving empty files", namespace, pod)
		return closedResponse(cfg, current)
	}

	resp, err := p.fetch(ctx, cfg)
	if err != nil {
		p.changeCheckFailed(cfg, "fetching changed secrets", err)
		return keepVersions(cfg, previous)
	}
	// Decided on what is actually served, so a listing cached just before a pod was handed newer
	// versions cannot reopen its window for nothing.
	if !maps.Equal(delivered, versionMap(resp.ObjectVersion)) {
		reopenedAt = now
		metrics.ReopenedWindows.WithLabelValues(namespace, pod).Inc()
		log.Printf("secrets changed for pod %s/%s, reopening its read window for %s",
			namespace, pod, cfg.Parameters.ReopenDuration)
	} else if !reopened {
		return closedResponse(cfg, delivered)
	}
	resp.ObjectVersion = append(resp.ObjectVersion, reopenState(reopenedAt))
	return resp
}

func (p *Provider) changeCheckFailed(cfg config.Config, step string, err error) {
	namespace, pod := cfg.Parameters.PodInfo.Namespace, cfg.Parameters.PodInfo.Name
	metrics.ChangeCheckErrors.WithLabelValues(namespace, pod).Inc()
	log.Printf("read window closed for pod %s/%s, serving empty files: %s failed: %v", namespace, pod, step, err)
}

// previousVersions prefers the versions the request carries, which the driver's rotation reconciler
// sends, over a read of its record, which is all a kubelet republish leaves.
func (p *Provider) previousVersions(ctx context.Context, cfg config.Config) (map[string]string, error) {
	if len(cfg.CurrentObjectVersions) > 0 || p.versions == nil {
		return cfg.CurrentObjectVersions, nil
	}
	params := cfg.Parameters
	versions, ok, err := p.versions.Get(ctx, params.PodInfo.Namespace, params.PodInfo.Name,
		string(params.PodInfo.UID), params.SecretProviderClass, cfg.TargetPath)
	if err != nil || !ok {
		return nil, err
	}
	return versions, nil
}

// currentFingerprints returns the versions a mount would report now, from listings that may come from
// the cache. It only logs in on a miss.
func (p *Provider) currentFingerprints(ctx context.Context, cfg config.Config) (map[string]string, error) {
	var client infisical.SecretsInterface
	listed := make(map[string][]models.Secret)
	for _, secret := range cfg.Parameters.Secrets {
		path := secret.SecretPath
		if _, done := listed[path]; done {
			continue
		}
		secrets, err := p.listings.load(listingKeyFor(cfg, path), func() ([]models.Secret, error) {
			if client == nil {
				var err error
				if client, err = p.login(ctx, cfg); err != nil {
					return nil, err
				}
			}
			return listPath(client, cfg, path)
		})
		if err != nil {
			return nil, err
		}
		listed[path] = secrets
	}

	resp, err := buildResponse(cfg, listed)
	if err != nil {
		return nil, err
	}
	return versionMap(resp.ObjectVersion), nil
}

func versionMap(versions []*pb.ObjectVersion) map[string]string {
	m := make(map[string]string, len(versions))
	for _, v := range versions {
		m[v.Id] = v.Version
	}
	return m
}

// parseDelivered splits recorded versions into the delivered files' fingerprints and the start of the
// reopen in progress, if any. known is false when the versions carry no reopen state: they were not
// written by a provider checking for changes, and cannot serve as a baseline.
func parseDelivered(versions map[string]string) (delivered map[string]string, reopenedAt time.Time, known bool) {
	state, ok := versions[reopenStateID]
	if !ok {
		return nil, time.Time{}, false
	}
	started, err := strconv.ParseInt(state, 10, 64)
	if err != nil {
		return nil, time.Time{}, false
	}
	if started > 0 {
		reopenedAt = time.Unix(started, 0)
	}

	delivered = make(map[string]string, len(versions))
	for id, version := range versions {
		if id != reopenStateID && id != config.ClosedWindowMarker {
			delivered[id] = version
		}
	}
	return delivered, reopenedAt, true
}

// closedResponse serves the closed files while reporting fingerprints as delivered, and no reopen in
// progress.
func closedResponse(cfg config.Config, fingerprints map[string]string) *pb.MountResponse {
	files, marker := closedFiles(cfg)
	ov := make([]*pb.ObjectVersion, 0, len(fingerprints)+2)
	for _, id := range sortedKeys(fingerprints) {
		ov = append(ov, &pb.ObjectVersion{Id: id, Version: fingerprints[id]})
	}
	if marker {
		ov = append(ov, &pb.ObjectVersion{Id: config.ClosedWindowMarker, Version: closedVersion})
	}
	ov = append(ov, reopenState(time.Time{}))
	return &pb.MountResponse{ObjectVersion: ov, Files: files}
}

// keepVersions serves the closed files and reports the previous versions unchanged.
func keepVersions(cfg config.Config, previous map[string]string) *pb.MountResponse {
	if len(previous) == 0 {
		return emptyResponse(cfg)
	}
	files, _ := closedFiles(cfg)
	ov := make([]*pb.ObjectVersion, 0, len(previous))
	for _, id := range sortedKeys(previous) {
		ov = append(ov, &pb.ObjectVersion{Id: id, Version: previous[id]})
	}
	return &pb.MountResponse{ObjectVersion: ov, Files: files}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

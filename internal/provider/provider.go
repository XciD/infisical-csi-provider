package provider

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	infisical "github.com/infisical/go-sdk"
	"github.com/infisical/go-sdk/packages/models"
	"github.com/infisical/infisical-csi-provider/internal/config"
	"github.com/infisical/infisical-csi-provider/internal/window"
	pb "sigs.k8s.io/secrets-store-csi-driver/provider/v1alpha1"
)

type Provider struct {
	pods window.PodSource
	// versions and listings are only consulted for classes with a reopenDuration. Either may be nil:
	// without versions only the request's own versions are known, and without listings every change
	// check goes to Infisical.
	versions VersionSource
	listings *ListingCache
	now      func() time.Time
	// login is swapped out in tests, so a mount can be exercised end to end without Infisical.
	login func(ctx context.Context, cfg config.Config) (infisical.SecretsInterface, error)
}

func NewProvider(pods window.PodSource, versions VersionSource, listings *ListingCache) *Provider {
	return &Provider{pods: pods, versions: versions, listings: listings, now: time.Now, login: login}
}

func (p *Provider) HandleMountRequest(ctx context.Context, cfg config.Config) (*pb.MountResponse, error) {
	// Outside its read window a pod is served empty files, and Infisical is not called at all: the
	// secret never leaves the platform, rather than being fetched and then withheld.
	if cfg.Parameters.WindowDuration > 0 {
		open, err := window.IsOpen(ctx, p.pods, window.Pod{
			Namespace: cfg.Parameters.PodInfo.Namespace,
			Name:      cfg.Parameters.PodInfo.Name,
			UID:       string(cfg.Parameters.PodInfo.UID),
			Volume:    cfg.VolumeName,
		}, cfg.Parameters.WindowDuration)
		if err != nil {
			return nil, err
		}
		if !open && cfg.Parameters.ReopenDuration > 0 {
			return p.closedWindowResponse(ctx, cfg), nil
		}
		if !open {
			log.Printf("read window closed for pod %s/%s, serving empty files",
				cfg.Parameters.PodInfo.Namespace, cfg.Parameters.PodInfo.Name)
			return emptyResponse(cfg), nil
		}
	}

	resp, err := p.fetch(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Parameters.ReopenDuration > 0 {
		// Marks the versions as a baseline later change checks can trust. See reopen.go.
		resp.ObjectVersion = append(resp.ObjectVersion, reopenState(time.Time{}))
	}
	return resp, nil
}

// fetch logs in and resolves every configured secret, values included. For classes with a
// reopenDuration the listings also refresh the change-check cache, so a check never compares what a
// pod was just given against an older listing.
func (p *Provider) fetch(ctx context.Context, cfg config.Config) (*pb.MountResponse, error) {
	client, err := p.login(ctx, cfg)
	if err != nil {
		return nil, err
	}
	listed, err := listPaths(client, cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Parameters.ReopenDuration > 0 && p.listings != nil {
		for path, secrets := range listed {
			p.listings.put(listingKeyFor(cfg, path), secrets)
		}
	}
	resp, err := buildResponse(cfg, listed)
	if err != nil {
		return nil, err
	}
	for _, file := range resp.Files {
		log.Printf("secret added to mount response, directory: %v, file: %v", cfg.TargetPath, file.Path)
	}
	return resp, nil
}

func login(ctx context.Context, cfg config.Config) (infisical.SecretsInterface, error) {
	infisicalUrl := cfg.Parameters.InfisicalUrl
	if infisicalUrl == "" {
		infisicalUrl = cfg.HostUrl
	}

	infisicalClient := infisical.NewInfisicalClient(ctx, infisical.Config{
		SiteUrl:       infisicalUrl,
		CaCertificate: cfg.Parameters.CaCertificate,
	})

	// AWS auth signs an sts:GetCallerIdentity with the provider's own ambient credentials, so it works
	// on clusters whose API server Infisical cannot reach. Kubernetes auth needs Infisical to call
	// TokenReview, which a private API endpoint rules out.
	//
	// Every method is named rather than folded into a default, so adding one to the values config
	// accepts without handling it here fails as an unsupported method instead of silently attempting a
	// Kubernetes login with no token.
	var err error
	switch cfg.Parameters.AuthMethod {
	case config.AuthAws:
		_, err = infisicalClient.Auth().AwsIamAuthLogin(cfg.Parameters.IdentityId)
	case config.AuthKubernetes:
		_, err = infisicalClient.Auth().KubernetesRawServiceAccountTokenLogin(
			cfg.Parameters.IdentityId, cfg.Parameters.PodInfo.ServiceAccountToken)
	default:
		return nil, fmt.Errorf("unsupported auth method %q", cfg.Parameters.AuthMethod)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to login with %s auth [err=%s]", cfg.Parameters.AuthMethod, err)
	}

	return infisicalClient.Secrets(), nil
}

// secretsResponse resolves every configured secret with one List per distinct secretPath, rather
// than one Retrieve per key.
//
// With rotation enabled the driver re-invokes the provider on every poll, so a mount that configures
// many keys from one folder pays the per-key cost repeatedly, and once per pod.
func secretsResponse(client infisical.SecretsInterface, cfg config.Config) (*pb.MountResponse, error) {
	listed, err := listPaths(client, cfg)
	if err != nil {
		return nil, err
	}
	return buildResponse(cfg, listed)
}

// listPaths lists every distinct secretPath of the configuration once.
func listPaths(client infisical.SecretsInterface, cfg config.Config) (map[string][]models.Secret, error) {
	listedByPath := make(map[string][]models.Secret)
	for _, secret := range cfg.Parameters.Secrets {
		if _, done := listedByPath[secret.SecretPath]; done {
			continue
		}
		listed, err := listPath(client, cfg, secret.SecretPath)
		if err != nil {
			return nil, err
		}
		listedByPath[secret.SecretPath] = listed
	}
	return listedByPath, nil
}

func listPath(client infisical.SecretsInterface, cfg config.Config, path string) ([]models.Secret, error) {
	// AttachToProcessEnv is left off: it would export every value into the provider's own
	// environment, where it would outlive the mount. ExpandSecretReferences is left off too, which is
	// also what lets a secret's version stand for its value: an expanded reference could change
	// without the referencing secret's version moving.
	listed, err := client.List(infisical.ListSecretsOptions{
		ProjectID:      cfg.Parameters.ProjectId,
		Environment:    cfg.Parameters.EnvSlug,
		SecretPath:     path,
		IncludeImports: true,
	})
	if err != nil {
		return nil, err
	}
	// A nil listing would read as "not listed yet" to the loop above.
	if listed == nil {
		listed = []models.Secret{}
	}
	return listed, nil
}

// buildResponse turns the listings into files and object versions. Each version is a fingerprint of
// the secret's Infisical metadata, never of its value: the driver stores versions in a
// SecretProviderClassPodStatus, readable through the API server.
func buildResponse(cfg config.Config, listedByPath map[string][]models.Secret) (*pb.MountResponse, error) {
	byPath := make(map[string]map[string]models.Secret, len(listedByPath))
	for path, listed := range listedByPath {
		keys := make(map[string]models.Secret, len(listed))
		for _, sec := range listed {
			keys[sec.SecretKey] = sec
		}
		byPath[path] = keys
	}

	files := make([]*pb.File, 0, len(cfg.Parameters.Secrets))
	ov := make([]*pb.ObjectVersion, 0, len(cfg.Parameters.Secrets))
	// A folder entry names files after keys nobody listed, so two entries can claim the same file. The
	// driver would keep whichever came last, so the mount fails instead of picking a value silently.
	writers := map[string]string{config.ClosedWindowMarker: "the closed-window marker"}
	add := func(fileName, secretPath string, sec models.Secret) error {
		writer := fmt.Sprintf("secret %q at path %q", sec.SecretKey, secretPath)
		if previous, taken := writers[fileName]; taken {
			return fmt.Errorf("file %q would be written by both %s and %s", fileName, previous, writer)
		}
		writers[fileName] = writer

		files = append(files, &pb.File{Path: fileName, Mode: int32(cfg.FilePermission), Contents: []byte(sec.SecretValue)})
		// The path comes from the request: a listing does not carry one per secret. Same fields as
		// before, so an upgrade does not look like a rotation to the driver.
		ov = append(ov, &pb.ObjectVersion{Id: fileName, Version: fingerprint(secretPath, sec)})
		return nil
	}

	for _, secret := range cfg.Parameters.Secrets {
		if secret.IsFolder() {
			for _, sec := range listedByPath[secret.SecretPath] {
				if !strings.HasPrefix(sec.SecretKey, secret.SecretKeyPrefix) {
					continue
				}
				if err := add(sec.SecretKey, secret.SecretPath, sec); err != nil {
					return nil, err
				}
			}
			continue
		}

		// Retrieve failed the mount on a key that does not exist, and a listing has to keep doing that
		// explicitly, so a typo in a SecretProviderClass cannot become a silently absent file.
		sec, found := byPath[secret.SecretPath][secret.SecretKey]
		if !found {
			return nil, fmt.Errorf("secret %q not found at path %q", secret.SecretKey, secret.SecretPath)
		}
		if err := add(secret.FileName, secret.SecretPath, sec); err != nil {
			return nil, err
		}
	}

	return &pb.MountResponse{ObjectVersion: ov, Files: files}, nil
}

// fingerprint identifies the revision of a secret from its id and version number, which Infisical
// bumps on every write. The format predates change checks, so pods mounted before them compare equal.
func fingerprint(secretPath string, sec models.Secret) string {
	return fmt.Sprintf("%s-%s-%s-%s", sec.ID, secretPath, sec.SecretKey, strconv.Itoa(sec.Version))
}

// closedVersion is reported for every file while the window is shut. It is deliberately constant: the
// driver writes back whatever payload we return regardless of the version, and reporting a stable one
// keeps it from raising a rotation event and rewriting the pod status on every poll.
const closedVersion = "read-window-closed"

// emptyResponse serves every configured file with no content, so the driver overwrites what it
// previously wrote.
//
// Folder entries cannot be listed without calling Infisical, so their files are not named here. The
// marker is added instead: it keeps the response from being empty, which the driver would ignore, and
// the driver removes every previously written file the response does not name.
func emptyResponse(cfg config.Config) *pb.MountResponse {
	files, _ := closedFiles(cfg)
	ov := make([]*pb.ObjectVersion, 0, len(files))
	for _, f := range files {
		ov = append(ov, &pb.ObjectVersion{Id: f.Path, Version: closedVersion})
	}
	return &pb.MountResponse{ObjectVersion: ov, Files: files}
}

// closedFiles returns the files served while the window is closed: every named entry empty, and the
// marker when there is any folder entry, which marker reports.
func closedFiles(cfg config.Config) (files []*pb.File, marker bool) {
	files = make([]*pb.File, 0, len(cfg.Parameters.Secrets)+1)
	for _, secret := range cfg.Parameters.Secrets {
		if secret.IsFolder() {
			marker = true
			continue
		}
		files = append(files, &pb.File{Path: secret.FileName, Mode: int32(cfg.FilePermission), Contents: []byte{}})
	}
	if marker {
		files = append(files, &pb.File{Path: config.ClosedWindowMarker, Mode: int32(cfg.FilePermission), Contents: []byte{}})
	}
	return files, marker
}

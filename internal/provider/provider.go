package provider

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"

	infisical "github.com/infisical/go-sdk"
	"github.com/infisical/go-sdk/packages/models"
	"github.com/infisical/infisical-csi-provider/internal/config"
	"github.com/infisical/infisical-csi-provider/internal/window"
	pb "sigs.k8s.io/secrets-store-csi-driver/provider/v1alpha1"
)

type Provider struct {
	pods window.PodSource
	// login is swapped out in tests, so a mount can be exercised end to end without Infisical.
	login func(ctx context.Context, cfg config.Config) (infisical.SecretsInterface, error)
}

func NewProvider(pods window.PodSource) *Provider {
	return &Provider{pods: pods, login: login}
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
		if !open {
			log.Printf("read window closed for pod %s/%s, serving empty files",
				cfg.Parameters.PodInfo.Namespace, cfg.Parameters.PodInfo.Name)
			return emptyResponse(cfg), nil
		}
	}

	secrets, err := p.login(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return secretsResponse(secrets, cfg)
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
	listedByPath := make(map[string][]models.Secret)
	byPath := make(map[string]map[string]models.Secret)
	for _, secret := range cfg.Parameters.Secrets {
		if _, done := byPath[secret.SecretPath]; done {
			continue
		}

		// AttachToProcessEnv is left off: it would export every value into the provider's own
		// environment, where it would outlive the mount.
		listed, err := client.List(infisical.ListSecretsOptions{
			ProjectID:      cfg.Parameters.ProjectId,
			Environment:    cfg.Parameters.EnvSlug,
			SecretPath:     secret.SecretPath,
			IncludeImports: true,
		})
		if err != nil {
			return nil, err
		}

		keys := make(map[string]models.Secret, len(listed))
		for _, sec := range listed {
			keys[sec.SecretKey] = sec
		}
		byPath[secret.SecretPath] = keys
		listedByPath[secret.SecretPath] = listed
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
		ov = append(ov, &pb.ObjectVersion{
			Id:      fileName,
			Version: fmt.Sprintf("%s-%s-%s-%s", sec.ID, secretPath, sec.SecretKey, strconv.Itoa(sec.Version)),
		})
		log.Printf("secret added to mount response, directory: %v, file: %v", cfg.TargetPath, fileName)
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
	files := make([]*pb.File, 0, len(cfg.Parameters.Secrets)+1)
	ov := make([]*pb.ObjectVersion, 0, len(cfg.Parameters.Secrets)+1)
	marker := false
	for _, secret := range cfg.Parameters.Secrets {
		if secret.IsFolder() {
			marker = true
			continue
		}
		files = append(files, &pb.File{Path: secret.FileName, Mode: int32(cfg.FilePermission), Contents: []byte{}})
		ov = append(ov, &pb.ObjectVersion{Id: secret.FileName, Version: closedVersion})
	}
	if marker {
		files = append(files, &pb.File{Path: config.ClosedWindowMarker, Mode: int32(cfg.FilePermission), Contents: []byte{}})
		ov = append(ov, &pb.ObjectVersion{Id: config.ClosedWindowMarker, Version: closedVersion})
	}
	return &pb.MountResponse{ObjectVersion: ov, Files: files}
}

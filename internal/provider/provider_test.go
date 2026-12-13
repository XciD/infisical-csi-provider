package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	infisical "github.com/infisical/go-sdk"
	"github.com/infisical/go-sdk/packages/models"
	"github.com/infisical/infisical-csi-provider/internal/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/secrets-store-csi-driver/pkg/util/fileutil"
	pb "sigs.k8s.io/secrets-store-csi-driver/provider/v1alpha1"
)

// fakeSecrets serves a fixed folder layout and counts what was asked of it.
type fakeSecrets struct {
	infisical.SecretsInterface

	folders map[string][]models.Secret
	calls   []infisical.ListSecretsOptions
	err     error
}

func (f *fakeSecrets) List(options infisical.ListSecretsOptions) ([]models.Secret, error) {
	f.calls = append(f.calls, options)
	if f.err != nil {
		return nil, f.err
	}
	return f.folders[options.SecretPath], nil
}

func secret(key string) models.Secret {
	return models.Secret{ID: "id-" + key, SecretKey: key, SecretValue: "value-" + key, Version: 1}
}

func configWith(secrets ...config.Secret) config.Config {
	return config.Config{
		FilePermission: 0o644,
		Parameters: config.Parameters{
			ProjectId: "project",
			EnvSlug:   "prod",
			Secrets:   secrets,
		},
	}
}

// The reason this file exists: a mount asking for many keys from one folder must cost one request,
// not one per key, because the driver repeats it on every rotation poll while the window is open.
func TestOneListPerPathNotPerKey(t *testing.T) {
	requested := make([]config.Secret, 0, 20)
	folder := make([]models.Secret, 0, 20)
	for i := range 20 {
		key := fmt.Sprintf("KEY_%d", i)
		requested = append(requested, config.Secret{FileName: key, SecretKey: key, SecretPath: "/"})
		folder = append(folder, secret(key))
	}

	client := &fakeSecrets{folders: map[string][]models.Secret{"/": folder}}

	resp, err := secretsResponse(client, configWith(requested...))
	if err != nil {
		t.Fatalf("secretsResponse: %v", err)
	}

	if len(client.calls) != 1 {
		t.Errorf("expected 1 List call for 20 keys in one folder, got %d", len(client.calls))
	}
	if len(resp.Files) != 20 || len(resp.ObjectVersion) != 20 {
		t.Fatalf("expected 20 files and 20 versions, got %d and %d", len(resp.Files), len(resp.ObjectVersion))
	}
	if got := string(resp.Files[3].Contents); got != "value-KEY_3" {
		t.Errorf("files[3] = %q, want %q", got, "value-KEY_3")
	}
}

func TestOneListPerDistinctPath(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{
		"/":        {secret("A"), secret("B")},
		"/nested/": {secret("C")},
	}}

	_, err := secretsResponse(client, configWith(
		config.Secret{FileName: "A", SecretKey: "A", SecretPath: "/"},
		config.Secret{FileName: "B", SecretKey: "B", SecretPath: "/"},
		config.Secret{FileName: "C", SecretKey: "C", SecretPath: "/nested/"},
	))
	if err != nil {
		t.Fatalf("secretsResponse: %v", err)
	}

	if len(client.calls) != 2 {
		t.Errorf("expected 2 List calls for 2 distinct paths, got %d", len(client.calls))
	}
}

// An empty folder must not be re-listed once per key that wanted something from it.
func TestEmptyFolderIsListedOnce(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{}}

	_, err := secretsResponse(client, configWith(
		config.Secret{FileName: "A", SecretKey: "A", SecretPath: "/"},
		config.Secret{FileName: "B", SecretKey: "B", SecretPath: "/"},
	))
	if err == nil {
		t.Fatal("expected an error for a key that does not exist")
	}

	if len(client.calls) != 1 {
		t.Errorf("expected 1 List call, got %d", len(client.calls))
	}
}

// Retrieve failed the mount on a missing key, and dropping to a listing must not turn that into a
// file that is quietly absent.
func TestMissingKeyFailsTheMount(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("PRESENT")}}}

	_, err := secretsResponse(client, configWith(
		config.Secret{FileName: "PRESENT", SecretKey: "PRESENT", SecretPath: "/"},
		config.Secret{FileName: "ABSENT", SecretKey: "ABSENT", SecretPath: "/"},
	))
	if err == nil {
		t.Fatal("expected an error naming the missing key")
	}
	if got := err.Error(); !strings.Contains(got, "ABSENT") {
		t.Errorf("error should name the missing key, got %q", got)
	}
}

// Two files fed by the same Infisical secret used to collide: the response was keyed by secret ID, so
// the second entry replaced the first and only one file was written.
func TestSameSecretCanFeedTwoFiles(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("TOKEN")}}}

	resp, err := secretsResponse(client, configWith(
		config.Secret{FileName: "TOKEN", SecretKey: "TOKEN", SecretPath: "/"},
		config.Secret{FileName: "TOKEN_COPY", SecretKey: "TOKEN", SecretPath: "/"},
	))
	if err != nil {
		t.Fatalf("secretsResponse: %v", err)
	}

	if len(resp.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(resp.Files))
	}
	if resp.Files[0].Path != "TOKEN" || resp.Files[1].Path != "TOKEN_COPY" {
		t.Errorf("unexpected file names: %q and %q", resp.Files[0].Path, resp.Files[1].Path)
	}
}

func TestListErrorFailsTheMount(t *testing.T) {
	client := &fakeSecrets{err: fmt.Errorf("infisical is down")}

	if _, err := secretsResponse(client, configWith(
		config.Secret{FileName: "A", SecretKey: "A", SecretPath: "/"},
	)); err == nil {
		t.Fatal("expected the List error to fail the mount")
	}
}

func paths(resp *pb.MountResponse) []string {
	names := make([]string, 0, len(resp.Files))
	for _, f := range resp.Files {
		names = append(names, f.Path)
	}
	return names
}

func TestFolderEntryMountsEveryKey(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/app": {secret("A"), secret("B")}}}

	resp, err := secretsResponse(client, configWith(config.Secret{SecretPath: "/app"}))
	if err != nil {
		t.Fatalf("secretsResponse: %v", err)
	}

	if got := strings.Join(paths(resp), ","); got != "A,B" {
		t.Errorf("files = %s, want A,B", got)
	}
	if got := string(resp.Files[1].Contents); got != "value-B" {
		t.Errorf("B = %q, want %q", got, "value-B")
	}
	if len(resp.ObjectVersion) != 2 || resp.ObjectVersion[0].Id != "A" {
		t.Errorf("unexpected object versions: %v", resp.ObjectVersion)
	}
}

func TestFolderEntryFiltersByPrefix(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{
		"/": {secret("CDN_A"), secret("OTHER"), secret("CDN_B")},
	}}

	resp, err := secretsResponse(client, configWith(config.Secret{SecretPath: "/", SecretKeyPrefix: "CDN_"}))
	if err != nil {
		t.Fatalf("secretsResponse: %v", err)
	}

	if got := strings.Join(paths(resp), ","); got != "CDN_A,CDN_B" {
		t.Errorf("files = %s, want CDN_A,CDN_B", got)
	}
}

// An empty folder is not an error: runtime overrides may simply not exist yet.
func TestEmptyFolderEntryMountsNothing(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{}}

	resp, err := secretsResponse(client, configWith(config.Secret{SecretPath: "/overrides"}))
	if err != nil {
		t.Fatalf("secretsResponse: %v", err)
	}
	if len(resp.Files) != 0 {
		t.Errorf("expected no files, got %v", paths(resp))
	}
}

func TestFolderAndListedEntriesShareOneList(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("A"), secret("B")}}}

	resp, err := secretsResponse(client, configWith(
		config.Secret{FileName: "renamed", SecretKey: "A", SecretPath: "/"},
		config.Secret{SecretPath: "/", SecretKeyPrefix: "B"},
	))
	if err != nil {
		t.Fatalf("secretsResponse: %v", err)
	}

	if len(client.calls) != 1 {
		t.Errorf("expected 1 List call, got %d", len(client.calls))
	}
	if got := strings.Join(paths(resp), ","); got != "renamed,B" {
		t.Errorf("files = %s, want renamed,B", got)
	}
}

func TestFileNameCollisionsFailTheMount(t *testing.T) {
	folders := map[string][]models.Secret{
		"/a": {secret("TOKEN")},
		"/b": {secret("TOKEN")},
	}
	cases := map[string][]config.Secret{
		"two folders": {
			{SecretPath: "/a"},
			{SecretPath: "/b"},
		},
		"folder then listed": {
			{SecretPath: "/a"},
			{FileName: "TOKEN", SecretKey: "TOKEN", SecretPath: "/b"},
		},
		"listed then folder": {
			{FileName: "TOKEN", SecretKey: "TOKEN", SecretPath: "/a"},
			{SecretPath: "/b"},
		},
	}
	for name, secrets := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := secretsResponse(&fakeSecrets{folders: folders}, configWith(secrets...))
			if err == nil {
				t.Fatal("expected a collision error")
			}
			for _, want := range []string{`"TOKEN"`, `"/a"`, `"/b"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error should mention %s, got %q", want, err)
				}
			}
		})
	}
}

func TestKeyNamedLikeTheMarkerFailsTheMount(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret(config.ClosedWindowMarker)}}}

	if _, err := secretsResponse(client, configWith(config.Secret{SecretPath: "/"})); err == nil {
		t.Fatal("expected the reserved marker name to fail the mount")
	}
}

type fakePods struct{ startedAgo time.Duration }

func (f fakePods) Get(_ context.Context, namespace, name, _ string) (*corev1.Pod, error) {
	start := metav1.NewTime(time.Now().Add(-f.startedAgo))
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, CreationTimestamp: start},
		Status:     corev1.PodStatus{StartTime: &start},
	}, nil
}

func mount(t *testing.T, startedAgo time.Duration, client *fakeSecrets, secrets ...config.Secret) (*pb.MountResponse, bool) {
	t.Helper()
	loggedIn := false
	p := &Provider{
		pods: fakePods{startedAgo: startedAgo},
		login: func(context.Context, config.Config) (infisical.SecretsInterface, error) {
			loggedIn = true
			return client, nil
		},
	}
	cfg := configWith(secrets...)
	cfg.Parameters.WindowDuration = 5 * time.Minute
	resp, err := p.HandleMountRequest(context.Background(), cfg)
	if err != nil {
		t.Fatalf("HandleMountRequest: %v", err)
	}
	return resp, loggedIn
}

func TestOpenWindowServesSecrets(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("A")}}}

	resp, loggedIn := mount(t, time.Minute, client, config.Secret{SecretPath: "/"})

	if !loggedIn {
		t.Error("expected a login while the window is open")
	}
	if got := strings.Join(paths(resp), ","); got != "A" {
		t.Errorf("files = %s, want A", got)
	}
}

// The driver writes nothing for a response without files, which would leave the folder's files
// readable after the window closed. Exactly one marker file makes it drop them.
func TestClosedWindowFolderEntryServesOnlyTheMarker(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("A")}}}

	resp, loggedIn := mount(t, time.Hour, client, config.Secret{SecretPath: "/"})

	if loggedIn || len(client.calls) != 0 {
		t.Error("Infisical must not be called while the window is closed")
	}
	if len(resp.Files) != 1 || resp.Files[0].Path != config.ClosedWindowMarker || len(resp.Files[0].Contents) != 0 {
		t.Fatalf("expected only an empty %s, got %v", config.ClosedWindowMarker, resp.Files)
	}
	if len(resp.ObjectVersion) != 1 || resp.ObjectVersion[0].Version != closedVersion {
		t.Errorf("unexpected object versions: %v", resp.ObjectVersion)
	}
	// The driver runs this same check before writing, and would reject the whole response.
	if err := fileutil.Validate(resp.Files); err != nil {
		t.Errorf("the driver would reject the marker: %v", err)
	}
}

func TestClosedWindowMixedEntriesServeEmptyFilesAndTheMarker(t *testing.T) {
	resp, _ := mount(t, time.Hour, &fakeSecrets{},
		config.Secret{FileName: "listed", SecretKey: "A", SecretPath: "/"},
		config.Secret{SecretPath: "/overrides"},
		config.Secret{SecretPath: "/more"},
	)

	if got := strings.Join(paths(resp), ","); got != "listed,"+config.ClosedWindowMarker {
		t.Errorf("files = %s, want listed and one marker", got)
	}
	for _, f := range resp.Files {
		if len(f.Contents) != 0 {
			t.Errorf("%s should be empty, got %q", f.Path, f.Contents)
		}
	}
}

func TestClosedWindowListedEntriesServeNoMarker(t *testing.T) {
	resp, _ := mount(t, time.Hour, &fakeSecrets{},
		config.Secret{FileName: "a", SecretKey: "A", SecretPath: "/"},
		config.Secret{FileName: "b", SecretKey: "B", SecretPath: "/"},
	)

	if got := strings.Join(paths(resp), ","); got != "a,b" {
		t.Errorf("files = %s, want a,b", got)
	}
}

// Runs the driver's own writer over an open then a closed response, as rotation would.
func TestDriverDropsFolderFilesWhenTheWindowCloses(t *testing.T) {
	dir := t.TempDir()
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("A"), secret("B")}}}

	open, _ := mount(t, time.Minute, client, config.Secret{SecretPath: "/"})
	if err := fileutil.WritePayloads(dir, open.Files); err != nil {
		t.Fatalf("writing the open response: %v", err)
	}
	closed, _ := mount(t, time.Hour, client, config.Secret{SecretPath: "/"})
	if err := fileutil.WritePayloads(dir, closed.Files); err != nil {
		t.Fatalf("writing the closed response: %v", err)
	}

	for _, gone := range []string{"A", "B"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s should have been removed, got %v", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, config.ClosedWindowMarker)); err != nil {
		t.Errorf("marker missing: %v", err)
	}
}

// A restart after the window reopens it: the driver's writer must then replace the marker with the
// folder's files again.
func TestDriverRefillsFolderFilesWhenTheWindowReopens(t *testing.T) {
	dir := t.TempDir()
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("A")}}}

	closed, _ := mount(t, time.Hour, client, config.Secret{SecretPath: "/"})
	if err := fileutil.WritePayloads(dir, closed.Files); err != nil {
		t.Fatalf("writing the closed response: %v", err)
	}
	reopened, _ := mount(t, time.Second, client, config.Secret{SecretPath: "/"})
	if err := fileutil.WritePayloads(dir, reopened.Files); err != nil {
		t.Fatalf("writing the reopened response: %v", err)
	}

	if _, err := os.Lstat(filepath.Join(dir, config.ClosedWindowMarker)); !os.IsNotExist(err) {
		t.Errorf("marker should have been removed, got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "A")); err != nil || string(got) != "value-A" {
		t.Errorf("A = %q, %v; want value-A", got, err)
	}
}

type failingPods struct{}

func (failingPods) Get(context.Context, string, string, string) (*corev1.Pod, error) {
	return nil, fmt.Errorf("api server unreachable")
}

// Without a pod to judge the window by, serving secrets would hold it open and serving empty files
// would blank a pod that may still be starting. The mount fails, and Infisical is not called.
func TestWindowLookupFailureFailsTheMountWithoutCallingInfisical(t *testing.T) {
	loggedIn := false
	p := &Provider{
		pods: failingPods{},
		login: func(context.Context, config.Config) (infisical.SecretsInterface, error) {
			loggedIn = true
			return &fakeSecrets{}, nil
		},
	}
	cfg := configWith(config.Secret{SecretPath: "/"})
	cfg.Parameters.WindowDuration = time.Minute

	if resp, err := p.HandleMountRequest(context.Background(), cfg); err == nil {
		t.Fatalf("expected the mount to fail, got %v", resp)
	}
	if loggedIn {
		t.Error("Infisical must not be called when the window cannot be evaluated")
	}
}

// Classes without a window must not start depending on the API server.
func TestNoWindowSkipsThePodLookup(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {secret("A")}}}
	p := &Provider{
		pods: failingPods{},
		login: func(context.Context, config.Config) (infisical.SecretsInterface, error) {
			return client, nil
		},
	}

	resp, err := p.HandleMountRequest(context.Background(), configWith(config.Secret{SecretPath: "/"}))
	if err != nil {
		t.Fatalf("HandleMountRequest: %v", err)
	}
	if got := strings.Join(paths(resp), ","); got != "A" {
		t.Errorf("files = %s, want A", got)
	}
}

func TestLoginFailureFailsTheMount(t *testing.T) {
	p := &Provider{
		pods: fakePods{startedAgo: time.Second},
		login: func(context.Context, config.Config) (infisical.SecretsInterface, error) {
			return nil, fmt.Errorf("infisical is unreachable")
		},
	}
	cfg := configWith(config.Secret{SecretPath: "/"})
	cfg.Parameters.WindowDuration = time.Minute

	if resp, err := p.HandleMountRequest(context.Background(), cfg); err == nil {
		t.Fatalf("expected the mount to fail, got %v", resp)
	}
}

package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	infisical "github.com/infisical/go-sdk"
	"github.com/infisical/go-sdk/packages/models"
	"github.com/infisical/infisical-csi-provider/internal/config"
	"github.com/infisical/infisical-csi-provider/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/secrets-store-csi-driver/pkg/util/fileutil"
	pb "sigs.k8s.io/secrets-store-csi-driver/provider/v1alpha1"
)

const (
	testWindow   = 5 * time.Minute
	testReopen   = 2 * time.Minute
	testTTL      = 30 * time.Second
	republish    = 70 * time.Second
	settledStart = -time.Hour
)

// startedPods reports a pod whose containers started at a settable time.
type startedPods struct{ startedAt time.Time }

func (f *startedPods) Get(_ context.Context, namespace, name, _ string) (*corev1.Pod, error) {
	start := metav1.NewTime(f.startedAt)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, CreationTimestamp: start},
		Status:     corev1.PodStatus{StartTime: &start},
	}, nil
}

// driverRecord stands in for the driver's SecretProviderClassPodStatus.
type driverRecord struct {
	versions map[string]string
	err      error
	reads    int
}

func (r *driverRecord) Get(context.Context, string, string, string, string, string) (map[string]string, bool, error) {
	r.reads++
	if r.err != nil {
		return nil, false, r.err
	}
	if r.versions == nil {
		return nil, false, nil
	}
	copied := make(map[string]string, len(r.versions))
	for k, v := range r.versions {
		copied[k] = v
	}
	return copied, true, nil
}

// harness plays the driver: it calls Mount on every republish, writes the files with the driver's own
// writer, and records the returned versions where the next call reads them.
type harness struct {
	t        *testing.T
	client   *fakeSecrets
	pods     *startedPods
	record   *driverRecord
	cache    *ListingCache
	provider *Provider
	cfg      config.Config
	dir      string
	now      time.Time
	logins   int
	loginErr error
}

func newHarness(t *testing.T, folders map[string][]models.Secret, secrets ...config.Secret) *harness {
	t.Helper()
	h := &harness{
		t:      t,
		client: &fakeSecrets{folders: folders},
		pods:   &startedPods{startedAt: time.Now()},
		record: &driverRecord{},
		cfg:    configWith(secrets...),
		dir:    t.TempDir(),
		now:    time.Unix(1_700_000_000, 0),
	}
	h.cfg.Parameters.WindowDuration = testWindow
	h.cfg.Parameters.ReopenDuration = testReopen
	h.cfg.Parameters.AuthMethod = config.AuthKubernetes
	h.cfg.Parameters.IdentityId = "identity"
	h.cfg.Parameters.PodInfo = config.PodInfo{Namespace: "ns", Name: t.Name(), ServiceAccountName: "sa"}
	h.cache = NewListingCache(testTTL)
	h.cache.now = func() time.Time { return h.now }
	h.provider = &Provider{
		pods:     h.pods,
		versions: h.record,
		listings: h.cache,
		now:      func() time.Time { return h.now },
		login: func(context.Context, config.Config) (infisical.SecretsInterface, error) {
			h.logins++
			if h.loginErr != nil {
				return nil, h.loginErr
			}
			return h.client, nil
		},
	}
	return h
}

func (h *harness) mount() *pb.MountResponse {
	h.t.Helper()
	resp, err := h.provider.HandleMountRequest(context.Background(), h.cfg)
	if err != nil {
		h.t.Fatalf("HandleMountRequest: %v", err)
	}
	if len(resp.ObjectVersion) == 0 {
		h.t.Fatal("the driver rejects a response without object versions")
	}
	if len(resp.Files) > 0 {
		if err := fileutil.WritePayloads(h.dir, resp.Files); err != nil {
			h.t.Fatalf("driver write: %v", err)
		}
	}
	h.record.versions = versionMap(resp.ObjectVersion)
	return resp
}

// republish moves the clock to the next republish and mounts.
func (h *harness) republish() *pb.MountResponse {
	h.t.Helper()
	h.now = h.now.Add(republish)
	return h.mount()
}

// startedThenClosed mounts inside the start window, then makes the window closed.
func (h *harness) startedThenClosed() {
	h.t.Helper()
	h.pods.startedAt = time.Now()
	h.mount()
	h.pods.startedAt = time.Now().Add(settledStart)
}

func (h *harness) set(path string, secrets ...models.Secret) {
	h.client.folders[path] = secrets
}

func reopens(t *testing.T) float64 {
	return testutil.ToFloat64(metrics.ReopenedWindows.WithLabelValues("ns", t.Name()))
}

func checkErrors(t *testing.T) float64 {
	return testutil.ToFloat64(metrics.ChangeCheckErrors.WithLabelValues("ns", t.Name()))
}

func versioned(key string, version int) models.Secret {
	return models.Secret{
		ID: "id-" + key, SecretKey: key, Version: version,
		SecretValue: fmt.Sprintf("value-%s-v%d", key, version),
	}
}

func served(resp *pb.MountResponse) bool {
	for _, f := range resp.Files {
		if f.Path == config.ClosedWindowMarker || len(f.Contents) == 0 {
			return false
		}
	}
	return true
}

func reopenedAt(t *testing.T, resp *pb.MountResponse) string {
	t.Helper()
	state, ok := versionMap(resp.ObjectVersion)[reopenStateID]
	if !ok {
		t.Fatalf("response carries no %s: %v", reopenStateID, resp.ObjectVersion)
	}
	return state
}

func (h *harness) onDisk() map[string]string {
	h.t.Helper()
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "..") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(h.dir, e.Name()))
		if err != nil {
			h.t.Fatal(err)
		}
		files[e.Name()] = string(data)
	}
	return files
}

func TestUnchangedSecretsStayClosed(t *testing.T) {
	h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}}, config.Secret{SecretPath: "/"})
	before := reopens(t)

	h.pods.startedAt = time.Now()
	start := h.mount()
	if !served(start) || reopenedAt(t, start) != "0" {
		t.Fatalf("start window: served=%v versions=%v", served(start), start.ObjectVersion)
	}
	h.pods.startedAt = time.Now().Add(settledStart)

	for i := range 20 {
		resp := h.republish()
		if served(resp) {
			t.Fatalf("republish %d served secrets without a change", i)
		}
		if got := versionMap(resp.ObjectVersion)["A"]; got != versionMap(start.ObjectVersion)["A"] {
			t.Fatalf("republish %d reported %q for A, want the delivered %q", i, got, versionMap(start.ObjectVersion)["A"])
		}
	}
	if got := reopens(t) - before; got != 0 {
		t.Errorf("reopens = %v, want 0", got)
	}
}

func TestChangeReopensUntilReopenDurationEnds(t *testing.T) {
	cases := map[string]struct {
		secrets []config.Secret
		before  []models.Secret
		after   []models.Secret
	}{
		"named key, version bump": {
			[]config.Secret{{FileName: "a", SecretKey: "A", SecretPath: "/"}},
			[]models.Secret{versioned("A", 1)},
			[]models.Secret{versioned("A", 2)},
		},
		"folder, version bump": {
			[]config.Secret{{SecretPath: "/"}},
			[]models.Secret{versioned("A", 1), versioned("B", 1)},
			[]models.Secret{versioned("A", 1), versioned("B", 2)},
		},
		"folder, key added": {
			[]config.Secret{{SecretPath: "/"}},
			[]models.Secret{versioned("A", 1)},
			[]models.Secret{versioned("A", 1), versioned("B", 1)},
		},
		"folder, key removed": {
			[]config.Secret{{SecretPath: "/"}},
			[]models.Secret{versioned("A", 1), versioned("B", 1)},
			[]models.Secret{versioned("A", 1)},
		},
		"folder, key replaced under the same name": {
			[]config.Secret{{SecretPath: "/"}},
			[]models.Secret{versioned("A", 1)},
			[]models.Secret{{ID: "another-id", SecretKey: "A", Version: 1, SecretValue: "recreated"}},
		},
		"folder with prefix, matching key added": {
			[]config.Secret{{SecretPath: "/", SecretKeyPrefix: "APP_"}},
			[]models.Secret{versioned("APP_A", 1)},
			[]models.Secret{versioned("APP_A", 1), versioned("APP_B", 1)},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, map[string][]models.Secret{"/": tc.before}, tc.secrets...)
			before := reopens(t)
			h.startedThenClosed()
			if served(h.republish()) {
				t.Fatal("served secrets before any change")
			}

			h.set("/", tc.after...)
			changedAt := h.now.Add(republish)
			resp := h.republish()
			if !served(resp) {
				t.Fatalf("change did not reopen the window: %v", paths(resp))
			}
			if got := reopenedAt(t, resp); got != strconv.FormatInt(changedAt.Unix(), 10) {
				t.Errorf("reopen state = %s, want %d", got, changedAt.Unix())
			}
			if got := reopens(t) - before; got != 1 {
				t.Errorf("reopens = %v, want 1", got)
			}

			// 70s into a 2m reopen.
			if resp := h.republish(); !served(resp) {
				t.Fatal("reopen ended early")
			}
			// 140s: over.
			resp = h.republish()
			if served(resp) {
				t.Fatal("reopen outlived reopenDuration")
			}
			if got := reopenedAt(t, resp); got != "0" {
				t.Errorf("reopen state after closing = %s, want 0", got)
			}
			for i := range 5 {
				if served(h.republish()) {
					t.Fatalf("republish %d after the reopen served secrets", i)
				}
			}
			if got := reopens(t) - before; got != 1 {
				t.Errorf("reopens = %v, want 1", got)
			}
		})
	}
}

// A change made during a reopen restarts it from that change, so the last value written is the one
// the application is guaranteed a full reopenDuration to pick up.
func TestChangeDuringAReopenRestartsIt(t *testing.T) {
	h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}}, config.Secret{SecretPath: "/"})
	before := reopens(t)
	h.startedThenClosed()

	h.set("/", versioned("A", 2))
	first := h.republish() // t=70s, reopen until 190s
	if !served(first) {
		t.Fatal("first change did not reopen")
	}

	h.set("/", versioned("A", 3))
	second := h.republish() // t=140s, restarted, until 260s
	if !served(second) {
		t.Fatal("window closed during a reopen")
	}
	if reopenedAt(t, second) == reopenedAt(t, first) {
		t.Error("second change did not restart the reopen")
	}
	if got := string(second.Files[0].Contents); got != "value-A-v3" {
		t.Errorf("served %q, want the latest value", got)
	}

	if resp := h.republish(); !served(resp) { // t=210s: past the first reopen, inside the second
		t.Fatal("restarted reopen ended with the first one")
	}
	if resp := h.republish(); served(resp) { // t=280s
		t.Fatal("restarted reopen outlived reopenDuration")
	}
	if got := reopens(t) - before; got != 2 {
		t.Errorf("reopens = %v, want 2", got)
	}
}

func TestDriverWritesClosedReopenedClosed(t *testing.T) {
	h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}},
		config.Secret{FileName: "named", SecretKey: "A", SecretPath: "/"},
		config.Secret{SecretPath: "/"},
	)
	h.startedThenClosed()

	h.republish()
	closed := map[string]string{"named": "", config.ClosedWindowMarker: ""}
	if got := h.onDisk(); fmt.Sprint(got) != fmt.Sprint(closed) {
		t.Fatalf("closed: on disk %v, want %v", got, closed)
	}

	h.set("/", versioned("A", 2), versioned("B", 1))
	h.republish()
	reopened := map[string]string{"named": "value-A-v2", "A": "value-A-v2", "B": "value-B-v1"}
	if got := h.onDisk(); fmt.Sprint(got) != fmt.Sprint(reopened) {
		t.Fatalf("reopened: on disk %v, want %v", got, reopened)
	}

	h.republish()
	h.republish()
	if got := h.onDisk(); fmt.Sprint(got) != fmt.Sprint(closed) {
		t.Fatalf("closed again: on disk %v, want %v", got, closed)
	}
}

func TestInfisicalErrorWhileClosedKeepsTheWindowClosed(t *testing.T) {
	for name, fail := range map[string]func(h *harness, err error){
		"list":  func(h *harness, err error) { h.client.err = err },
		"login": func(h *harness, err error) { h.loginErr = err },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}}, config.Secret{SecretPath: "/"})
			errorsBefore, reopensBefore := checkErrors(t), reopens(t)
			h.startedThenClosed()
			delivered := h.republish()

			fail(h, fmt.Errorf("infisical is unreachable"))
			h.set("/", versioned("A", 2))
			for i := range 3 {
				resp := h.republish()
				if served(resp) {
					t.Fatalf("failure %d served secrets", i)
				}
				if fmt.Sprint(versionMap(resp.ObjectVersion)) != fmt.Sprint(versionMap(delivered.ObjectVersion)) {
					t.Fatalf("failure %d changed versions to %v, want %v", i, resp.ObjectVersion, delivered.ObjectVersion)
				}
			}
			if got := checkErrors(t) - errorsBefore; got != 3 {
				t.Errorf("change check errors = %v, want 3", got)
			}

			fail(h, nil)
			if resp := h.republish(); !served(resp) {
				t.Fatal("change made during the outage was not detected after it")
			}
			if got := reopens(t) - reopensBefore; got != 1 {
				t.Errorf("reopens = %v, want 1", got)
			}
		})
	}
}

// Without the record of what was mounted there is nothing to compare with, so the window stays shut
// and the next readable record starts a new baseline.
func TestUnreadableRecordKeepsTheWindowClosed(t *testing.T) {
	h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}}, config.Secret{SecretPath: "/"})
	errorsBefore := checkErrors(t)
	h.startedThenClosed()

	h.record.err = fmt.Errorf("api server unreachable")
	resp := h.republish()
	if served(resp) {
		t.Fatal("served secrets without a record to compare with")
	}
	if got := checkErrors(t) - errorsBefore; got != 1 {
		t.Errorf("change check errors = %v, want 1", got)
	}

	h.record.err = nil
	if served(h.republish()) {
		t.Fatal("reopened on a record the provider did not write")
	}
	h.set("/", versioned("A", 2))
	if !served(h.republish()) {
		t.Fatal("change after the new baseline was not detected")
	}
}

func TestWithoutReopenDurationClosedWindowsNeverCallInfisical(t *testing.T) {
	h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}}, config.Secret{SecretPath: "/"})
	h.cfg.Parameters.ReopenDuration = 0
	h.startedThenClosed()
	h.logins, h.client.calls, h.record.reads = 0, nil, 0

	for i := range 5 {
		h.set("/", versioned("A", i+2))
		resp := h.republish()
		if served(resp) {
			t.Fatal("served secrets with the window closed")
		}
		for _, v := range resp.ObjectVersion {
			if v.Version != closedVersion {
				t.Errorf("version %s = %q, want %q", v.Id, v.Version, closedVersion)
			}
		}
	}
	if h.logins != 0 || len(h.client.calls) != 0 || h.record.reads != 0 {
		t.Errorf("logins=%d lists=%d record reads=%d, want none", h.logins, len(h.client.calls), h.record.reads)
	}
}

// Pods mounted by a provider without change checks carry versions it cannot trust. Reopening all of
// them on upgrade would hand every closed pod its secrets at once, so their current state is adopted.
func TestVersionsFromAnOlderProviderDoNotReopen(t *testing.T) {
	cases := map[string]map[string]string{
		"closed constant":    {"A": closedVersion, config.ClosedWindowMarker: closedVersion},
		"stale fingerprints": {"A": fingerprint("/", versioned("A", 1))},
		"no record":          nil,
		"unparsable state":   {"A": fingerprint("/", versioned("A", 1)), reopenStateID: "soon"},
	}
	for name, recorded := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 5)}}, config.Secret{SecretPath: "/"})
			before := reopens(t)
			h.pods.startedAt = time.Now().Add(settledStart)
			h.record.versions = recorded

			resp := h.mount()
			if served(resp) {
				t.Fatal("reopened on versions from an older provider")
			}
			if got := reopens(t) - before; got != 0 {
				t.Errorf("reopens = %v, want 0", got)
			}
			if got := versionMap(resp.ObjectVersion)["A"]; got != fingerprint("/", versioned("A", 5)) {
				t.Errorf("A = %q, want the current fingerprint adopted", got)
			}

			h.set("/", versioned("A", 6))
			if !served(h.republish()) {
				t.Fatal("change after adopting a baseline was not detected")
			}
		})
	}
}

func TestContainerRestartResetsTheReopenState(t *testing.T) {
	h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}}, config.Secret{SecretPath: "/"})
	before := reopens(t)
	h.startedThenClosed()
	h.set("/", versioned("A", 2))
	if !served(h.republish()) {
		t.Fatal("change did not reopen")
	}

	h.pods.startedAt = time.Now()
	resp := h.republish()
	if !served(resp) || reopenedAt(t, resp) != "0" {
		t.Fatalf("restart: served=%v state=%s, want a plain start window", served(resp), reopenedAt(t, resp))
	}

	h.pods.startedAt = time.Now().Add(settledStart)
	if served(h.republish()) {
		t.Fatal("the end of the start window reopened instead of closing")
	}
	if got := reopens(t) - before; got != 1 {
		t.Errorf("reopens = %v, want 1", got)
	}
}

// The driver's rotation reconciler sends the previous versions itself; the record is then not read.
func TestRequestVersionsAreUsedBeforeTheRecord(t *testing.T) {
	h := newHarness(t, map[string][]models.Secret{"/": {versioned("A", 1)}}, config.Secret{SecretPath: "/"})
	h.startedThenClosed()
	h.cfg.CurrentObjectVersions = h.record.versions
	h.record.versions, h.record.reads = nil, 0

	h.set("/", versioned("A", 2))
	h.now = h.now.Add(republish)
	resp, err := h.provider.HandleMountRequest(context.Background(), h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !served(resp) {
		t.Fatal("change against the request's versions did not reopen")
	}
	if h.record.reads != 0 {
		t.Errorf("record read %d times, want 0", h.record.reads)
	}
}

func TestCacheSharesOneListingAcrossPodsOfOneServiceAccount(t *testing.T) {
	client := &fakeSecrets{folders: map[string][]models.Secret{"/": {versioned("A", 1)}}}
	cache := NewListingCache(testTTL)
	logins := 0
	p := &Provider{
		listings: cache,
		login: func(context.Context, config.Config) (infisical.SecretsInterface, error) {
			logins++
			return client, nil
		},
	}
	cfgFor := func(pod, namespace, serviceAccount, auth string) config.Config {
		cfg := configWith(config.Secret{SecretPath: "/"})
		cfg.Parameters.AuthMethod = auth
		cfg.Parameters.IdentityId = "identity"
		cfg.Parameters.PodInfo = config.PodInfo{Name: pod, Namespace: namespace, ServiceAccountName: serviceAccount}
		return cfg
	}

	for i := range 10 {
		if _, err := p.currentFingerprints(context.Background(), cfgFor(fmt.Sprintf("pod-%d", i), "ns", "sa", config.AuthKubernetes)); err != nil {
			t.Fatal(err)
		}
	}
	if len(client.calls) != 1 || logins != 1 {
		t.Fatalf("10 pods of one service account: lists=%d logins=%d, want 1 each", len(client.calls), logins)
	}

	for _, other := range []config.Config{
		cfgFor("pod-x", "ns", "other-sa", config.AuthKubernetes),
		cfgFor("pod-y", "other-ns", "sa", config.AuthKubernetes),
		func() config.Config {
			cfg := cfgFor("pod-z", "ns", "sa", config.AuthKubernetes)
			cfg.Parameters.IdentityId = "other-identity"
			return cfg
		}(),
	} {
		calls := len(client.calls)
		if _, err := p.currentFingerprints(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if len(client.calls) != calls+1 {
			t.Errorf("%s/%s with identity %s reused another identity's listing",
				other.Parameters.PodInfo.Namespace, other.Parameters.PodInfo.ServiceAccountName, other.Parameters.IdentityId)
		}
	}

	// Under AWS auth the provider's own credentials sign in, so the service account plays no part.
	calls := len(client.calls)
	for _, sa := range []string{"sa", "other-sa"} {
		if _, err := p.currentFingerprints(context.Background(), cfgFor("pod", "ns", sa, config.AuthAws)); err != nil {
			t.Fatal(err)
		}
	}
	if len(client.calls) != calls+1 {
		t.Errorf("AWS auth: %d lists for one identity, want 1", len(client.calls)-calls)
	}

	for key, entry := range cache.entries {
		for _, sec := range entry.secrets {
			if sec.SecretValue != "" {
				t.Errorf("entry %s holds a value for %s", key, sec.SecretKey)
			}
		}
	}
}

func TestCacheExpires(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cache := NewListingCache(testTTL)
	cache.now = func() time.Time { return now }
	loads := 0
	list := func() ([]models.Secret, error) { loads++; return []models.Secret{versioned("A", 1)}, nil }

	for _, step := range []time.Duration{0, testTTL - time.Second, 2 * time.Second} {
		now = now.Add(step)
		if _, err := cache.load("key", list); err != nil {
			t.Fatal(err)
		}
	}
	if loads != 2 {
		t.Errorf("loads = %d, want 2: one fresh, one after the TTL", loads)
	}
	if NewListingCache(0) != nil {
		t.Error("a zero TTL should disable the cache")
	}
}

func TestCacheDoesNotKeepFailures(t *testing.T) {
	cache := NewListingCache(testTTL)
	if _, err := cache.load("key", func() ([]models.Secret, error) { return nil, fmt.Errorf("down") }); err == nil {
		t.Fatal("expected the failure")
	}
	if _, ok := cache.get("key"); ok {
		t.Error("a failed listing was cached")
	}
}

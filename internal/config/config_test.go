package config

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const targetPath = "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/secrets/mount"

// AWS auth keeps parsing away from service account tokens, which would need a cluster.
func attributes(t *testing.T, overrides map[string]string) string {
	t.Helper()
	params := map[string]string{
		"authMethod":                       "aws",
		"identityId":                       "identity",
		"projectId":                        "project",
		"envSlug":                          "prod",
		"csi.storage.k8s.io/pod.name":      "a-pod",
		"csi.storage.k8s.io/pod.namespace": "ns",
		"secrets": `
- fileName: db-password
  secretPath: /
  secretKey: DB_PASSWORD
`,
	}
	for k, v := range overrides {
		if v == "" {
			delete(params, k)
		} else {
			params[k] = v
		}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func parse(t *testing.T, overrides map[string]string) (Config, error) {
	t.Helper()
	return Parse(context.Background(), attributes(t, overrides), targetPath, "420", "https://infisical.example")
}

func TestParse(t *testing.T) {
	cfg, err := parse(t, map[string]string{"windowDuration": "5m"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if cfg.VolumeName != "secrets" {
		t.Errorf("VolumeName = %q, want secrets", cfg.VolumeName)
	}
	if cfg.FilePermission != 0o644 {
		t.Errorf("FilePermission = %o, want 644", cfg.FilePermission)
	}
	if cfg.Parameters.WindowDuration != 5*time.Minute {
		t.Errorf("WindowDuration = %v, want 5m", cfg.Parameters.WindowDuration)
	}
	if cfg.Parameters.PodInfo.Namespace != "ns" || cfg.Parameters.PodInfo.Name != "a-pod" {
		t.Errorf("unexpected pod info: %+v", cfg.Parameters.PodInfo)
	}
	want := Secret{FileName: "db-password", SecretPath: "/", SecretKey: "DB_PASSWORD"}
	if len(cfg.Parameters.Secrets) != 1 || cfg.Parameters.Secrets[0] != want {
		t.Errorf("Secrets = %+v, want [%+v]", cfg.Parameters.Secrets, want)
	}
	if cfg.Parameters.Secrets[0].IsFolder() {
		t.Error("an entry with a secretKey is not a folder entry")
	}
}

func TestParseReopenDuration(t *testing.T) {
	cfg, err := parse(t, map[string]string{
		"windowDuration":      "5m",
		"reopenDuration":      "2m",
		"secretProviderClass": "a-class",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Parameters.ReopenDuration != 2*time.Minute {
		t.Errorf("ReopenDuration = %v, want 2m", cfg.Parameters.ReopenDuration)
	}
	if cfg.Parameters.SecretProviderClass != "a-class" {
		t.Errorf("SecretProviderClass = %q, want a-class", cfg.Parameters.SecretProviderClass)
	}

	cfg, err = parse(t, map[string]string{"windowDuration": "5m"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Parameters.ReopenDuration != 0 {
		t.Errorf("ReopenDuration = %v without the parameter, want 0", cfg.Parameters.ReopenDuration)
	}
}

func TestParseFolderEntries(t *testing.T) {
	cfg, err := parse(t, map[string]string{"secrets": `
- fileName: db-password
  secretPath: /
  secretKey: DB_PASSWORD
- secretPath: /cdn
- secretPath: /overrides
  secretKeyPrefix: CDN_
`})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	secrets := cfg.Parameters.Secrets
	if len(secrets) != 3 {
		t.Fatalf("expected 3 entries, got %+v", secrets)
	}
	if secrets[0].IsFolder() || !secrets[1].IsFolder() || !secrets[2].IsFolder() {
		t.Errorf("unexpected folder flags: %+v", secrets)
	}
	if secrets[2].SecretPath != "/overrides" || secrets[2].SecretKeyPrefix != "CDN_" {
		t.Errorf("prefix entry = %+v", secrets[2])
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]struct {
		overrides map[string]string
		want      string
	}{
		"folder entry with a file name": {
			map[string]string{"secrets": "- fileName: x\n  secretPath: /\n"},
			"folder entry",
		},
		"prefix on a listed key": {
			map[string]string{"secrets": "- fileName: x\n  secretPath: /\n  secretKey: X\n  secretKeyPrefix: X\n"},
			"secretKeyPrefix",
		},
		"listed key without a file name": {
			map[string]string{"secrets": "- secretPath: /\n  secretKey: X\n"},
			"fileName",
		},
		"duplicate file name": {
			map[string]string{"secrets": "- {fileName: x, secretPath: /, secretKey: A}\n- {fileName: x, secretPath: /, secretKey: B}\n"},
			"more than one",
		},
		"reserved file name": {
			map[string]string{"secrets": "- {fileName: " + ClosedWindowMarker + ", secretPath: /, secretKey: A}\n"},
			"reserved",
		},
		"no secrets":           {map[string]string{"secrets": ""}, "at least one secret"},
		"malformed secrets":    {map[string]string{"secrets": "fileName: x"}, "unmarshal"},
		"unknown auth method":  {map[string]string{"authMethod": "gcp"}, "auth method"},
		"bad window":           {map[string]string{"windowDuration": "soon"}, "windowDuration"},
		"negative window":      {map[string]string{"windowDuration": "-1m"}, "positive"},
		"bad reopen":           {map[string]string{"windowDuration": "5m", "reopenDuration": "soon"}, "reopenDuration"},
		"zero reopen":          {map[string]string{"windowDuration": "5m", "reopenDuration": "0s"}, "positive"},
		"negative reopen":      {map[string]string{"windowDuration": "5m", "reopenDuration": "-1m"}, "positive"},
		"reopen, no window":    {map[string]string{"reopenDuration": "2m"}, "requires windowDuration"},
		"missing identity":     {map[string]string{"identityId": ""}, "identity id"},
		"missing project":      {map[string]string{"projectId": ""}, "project id"},
		"missing environment":  {map[string]string{"envSlug": ""}, "env slug"},
		"kubernetes, no token": {map[string]string{"authMethod": "kubernetes"}, "token"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parse(t, tc.overrides)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q should mention %q", err, tc.want)
			}
		})
	}
}

func TestParseKubernetesTokenForAudience(t *testing.T) {
	cfg, err := parse(t, map[string]string{
		"authMethod": "kubernetes",
		"audience":   "custom",
		"csi.storage.k8s.io/serviceAccount.tokens": `{"custom":{"token":"jwt"},"other":{"token":"no"}}`,
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Parameters.PodInfo.ServiceAccountToken != "jwt" {
		t.Errorf("token = %q, want the one for the configured audience", cfg.Parameters.PodInfo.ServiceAccountToken)
	}
}

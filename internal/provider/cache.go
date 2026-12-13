package provider

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/infisical/go-sdk/packages/models"
	"github.com/infisical/infisical-csi-provider/internal/config"
	"golang.org/x/sync/singleflight"
)

// ListingCache keeps recent listings for change checks, so the pods of one class sharing a node cost
// one Infisical read per path per TTL rather than one each per republish.
//
// Entries hold the metadata a fingerprint needs and nothing else: values are dropped before they are
// stored, so the cache never extends how long a secret value lives in the provider's memory.
type ListingCache struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[string]listingEntry
	loads   singleflight.Group
}

type listingEntry struct {
	secrets []models.Secret
	expires time.Time
}

// NewListingCache returns a cache keeping listings for ttl, or nil, which caches nothing, when ttl is
// not positive.
func NewListingCache(ttl time.Duration) *ListingCache {
	if ttl <= 0 {
		return nil
	}
	return &ListingCache{ttl: ttl, now: time.Now, entries: make(map[string]listingEntry)}
}

// listingKeyFor identifies whose view of a path a listing is.
//
// Two mounts share an entry only when Infisical would have given both the same answer. Under AWS auth
// the provider signs with its own credentials, so the machine identity decides. Under Kubernetes auth
// Infisical also checks the pod's service account token, by namespace, service account name and
// audience, so those are part of the key: a pod whose service account may not use an identity never
// sees what another pod's login listed.
func listingKeyFor(cfg config.Config, path string) string {
	params := cfg.Parameters
	parts := []string{
		cfg.HostUrl, params.AuthMethod, params.IdentityId, params.ProjectId, params.EnvSlug, path,
	}
	if params.AuthMethod != config.AuthAws {
		parts = append(parts, params.PodInfo.Namespace, params.PodInfo.ServiceAccountName,
			params.Audience, fmt.Sprint(params.UseDefaultAudience))
	}
	quoted := make([]string, len(parts))
	for i, part := range parts {
		quoted[i] = fmt.Sprintf("%q", part)
	}
	return strings.Join(quoted, "/")
}

// load returns the listing for key, calling list only when no live entry exists. Concurrent misses on
// one key share a single call. Failures are not cached.
func (c *ListingCache) load(key string, list func() ([]models.Secret, error)) ([]models.Secret, error) {
	if c == nil {
		return list()
	}
	if secrets, ok := c.get(key); ok {
		return secrets, nil
	}
	loaded, err, _ := c.loads.Do(key, func() (interface{}, error) {
		if secrets, ok := c.get(key); ok {
			return secrets, nil
		}
		secrets, err := list()
		if err != nil {
			return nil, err
		}
		return c.put(key, secrets), nil
	})
	if err != nil {
		return nil, err
	}
	return loaded.([]models.Secret), nil
}

func (c *ListingCache) get(key string) ([]models.Secret, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !c.now().Before(entry.expires) {
		return nil, false
	}
	return entry.secrets, true
}

// put stores a copy of secrets without their values, and returns it.
func (c *ListingCache) put(key string, secrets []models.Secret) []models.Secret {
	stripped := make([]models.Secret, 0, len(secrets))
	for _, sec := range secrets {
		stripped = append(stripped, models.Secret{ID: sec.ID, SecretKey: sec.SecretKey, Version: sec.Version})
	}
	if c == nil {
		return stripped
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for k, entry := range c.entries {
		if !now.Before(entry.expires) {
			delete(c.entries, k)
		}
	}
	c.entries[key] = listingEntry{secrets: stripped, expires: now.Add(c.ttl)}
	return stripped
}

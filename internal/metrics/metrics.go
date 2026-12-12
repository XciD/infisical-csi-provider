// Package metrics exposes the provider's Prometheus metrics.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// MountErrors counts failed mounts. A failed mount leaves the previously written files in place, so a
// read window that should have closed stays open until a mount succeeds again.
var MountErrors = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "infisical_csi_provider_mount_errors_total",
	Help: "Mount requests that failed, leaving the previously written files in place.",
}, []string{"namespace", "pod"})

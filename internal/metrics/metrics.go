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

// ReopenedWindows counts closed read windows reopened because a mounted secret changed in Infisical.
var ReopenedWindows = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "infisical_csi_provider_reopened_windows_total",
	Help: "Closed read windows reopened because a mounted secret changed.",
}, []string{"namespace", "pod"})

// ChangeCheckErrors counts failed checks for changes while a read window is closed. The mount still
// succeeds and stays closed, so a change made meanwhile is only noticed once a check succeeds.
var ChangeCheckErrors = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "infisical_csi_provider_change_check_errors_total",
	Help: "Checks for changed secrets that failed while the read window was closed.",
}, []string{"namespace", "pod"})

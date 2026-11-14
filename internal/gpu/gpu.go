// Package gpu defines the shape of GPU cost input. It is an interface only: there is no
// collector yet. The intent is idle GPU cost per team next to token cost, from data teams
// already have (NVIDIA DCGM exporter and kube-state-metrics), attributed with the same
// teams.yaml.
package gpu

import (
	"context"
	"time"
)

// Usage is the GPU time one workload held and actually used during a window.
type Usage struct {
	// Resource attributes used for team attribution, same keys as teams.yaml
	// (k8s.namespace.name, service.name, ...).
	Attributes map[string]string
	// Model of the GPU, e.g. "NVIDIA-H100-80GB" (DCGM label modelName).
	Model string
	// AllocatedSeconds is GPU time requested and bound to the workload
	// (kube_pod_container_resource_requests{resource="nvidia_com_gpu"} × time).
	AllocatedSeconds float64
	// UsedSeconds is the part of AllocatedSeconds the GPU was busy
	// (DCGM_FI_PROF_GR_ENGINE_ACTIVE, falling back to DCGM_FI_DEV_GPU_UTIL).
	// Idle time is AllocatedSeconds − UsedSeconds.
	UsedSeconds float64
	// Shared is true for time-sliced or MIG devices, where UsedSeconds cannot be
	// attributed to one workload with certainty.
	Shared bool
}

// Collector returns GPU usage for a window. Implementations read Prometheus, OTLP metrics
// or a file; none exists yet.
type Collector interface {
	Collect(ctx context.Context, start, end time.Time) ([]Usage, error)
}

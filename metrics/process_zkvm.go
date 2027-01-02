//go:build zkvm

package metrics

import "time"

// CollectProcessMetrics collects nothing: a zkVM guest has no process to
// watch, and watching costs it.
func CollectProcessMetrics(refresh time.Duration) {}

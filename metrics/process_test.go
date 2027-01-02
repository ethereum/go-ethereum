//go:build !zkvm

package metrics

import "testing"

func TestReadRuntimeValues(t *testing.T) {
	var v runtimeStats
	readRuntimeStats(&v)
	t.Logf("%+v", v)
}

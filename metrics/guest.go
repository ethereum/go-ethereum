//go:build !zkvm

package metrics

// A zkVM guest (the zkvm build tag) registers no metrics: see guest_zkvm.go.
const guest = false

var (
	guestCounter        *Counter
	guestCounterFloat64 *CounterFloat64
	guestGauge          *Gauge
	guestGaugeFloat64   *GaugeFloat64
	guestGaugeInfo      *GaugeInfo
	guestHistogram      Histogram
	guestMeter          *Meter
	guestResettingTimer *ResettingTimer
	guestTimer          *Timer
)

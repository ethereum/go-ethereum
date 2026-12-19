//go:build zkvm

package metrics

// A zkVM guest has nobody to report metrics to, and pays for every
// instruction: the four hundred metrics go-ethereum's packages register at
// init cost it some twelve million. Under the zkvm tag the constructors
// register nothing and hand every caller the same instance of each kind,
// which absorbs the updates and is never read.
const guest = true

var (
	guestCounter        = NewCounter()
	guestCounterFloat64 = NewCounterFloat64()
	guestGauge          = NewGauge()
	guestGaugeFloat64   = NewGaugeFloat64()
	guestGaugeInfo      = NewGaugeInfo()
	guestHistogram      = NewHistogram(NewUniformSample(1))
	guestMeter          = NewInactiveMeter()
	guestResettingTimer = NewResettingTimer()
	// A timer with the smallest parts: a one-entry sample (a timer's own
	// sample holds 1028) and a meter no ticker drives.
	guestTimer = &Timer{histogram: guestHistogram, meter: guestMeter}
)

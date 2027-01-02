//go:build !zkvm

package metrics

import (
	"fmt"
	"time"
)

// The example registers a timer of its own; a zkVM guest's registrations all
// hand out one shared timer, so it runs for the other builds.
func Example() {
	c := NewCounter()
	Register("money", c)
	c.Inc(17)

	// Threadsafe registration
	t := GetOrRegisterTimer("db.get.latency", nil)
	t.Time(func() { time.Sleep(10 * time.Millisecond) })
	t.Update(1)

	fmt.Println(c.Snapshot().Count())
	fmt.Println(t.Snapshot().Min())
	// Output: 17
	// 1
}

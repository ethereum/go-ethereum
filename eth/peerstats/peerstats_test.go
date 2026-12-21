// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package peerstats

import (
	"testing"
	"time"
)

// newStats returns a Stats with the given peer ids pre-registered, matching
// the production lifecycle where a peer is registered on connect before any
// of its signals arrive.
func newStats(ids ...string) *Stats {
	s := New()
	for _, id := range ids {
		s.NotifyPeerConnect(id)
	}
	return s
}

// TestPeerLifecycle verifies that a peer has an entry only between
// NotifyPeerConnect and NotifyPeerDrop, and that late signals don't recreate it.
func TestPeerLifecycle(t *testing.T) {
	s := New()

	// Signals for a peer that never connected are ignored.
	s.NotifyBlock(map[string]int{"ghost": 3}, map[string]int{"ghost": 5})
	s.NotifyRequestResult("ghost", 50*time.Millisecond, false)
	if n := len(s.GetAllPeerStats()); n != 0 {
		t.Fatalf("signals for unregistered peer must not create entries, got %d", n)
	}

	// Connecting creates an entry; registering again keeps its stats.
	s.NotifyPeerConnect("peerA")
	if _, ok := s.GetAllPeerStats()["peerA"]; !ok {
		t.Fatal("expected peerA entry after connect")
	}
	s.NotifyBlock(map[string]int{"peerA": 3}, nil)
	before := s.GetAllPeerStats()["peerA"].RecentIncluded
	s.NotifyPeerConnect("peerA")
	if got := s.GetAllPeerStats()["peerA"].RecentIncluded; got != before {
		t.Fatalf("second registration wiped stats: got RecentIncluded %f, want %f", got, before)
	}

	// Dropping removes the entry, and a late signal does not recreate it.
	s.NotifyPeerDrop("peerA")
	if _, ok := s.GetAllPeerStats()["peerA"]; ok {
		t.Fatal("NotifyPeerDrop should remove the entry")
	}
	s.NotifyBlock(map[string]int{"peerA": 1}, map[string]int{"peerA": 10})
	s.NotifyRequestResult("peerA", 50*time.Millisecond, false)
	if _, ok := s.GetAllPeerStats()["peerA"]; ok {
		t.Fatal("late signal after drop must not recreate the entry")
	}
}

// TestNotifyBlockEMAUpdate verifies both per-block EMAs, (1-α)·old + α·count,
// including the decay of a peer absent from a block.
func TestNotifyBlockEMAUpdate(t *testing.T) {
	s := newStats("peerA")
	check := func(step string, wantIncluded, wantFinalized float64) {
		t.Helper()
		ps := s.GetAllPeerStats()["peerA"]
		if d := ps.RecentIncluded - wantIncluded; d < -1e-12 || d > 1e-12 {
			t.Fatalf("%s: RecentIncluded %v, want %v", step, ps.RecentIncluded, wantIncluded)
		}
		if d := ps.RecentFinalized - wantFinalized; d < -1e-12 || d > 1e-12 {
			t.Fatalf("%s: RecentFinalized %v, want %v", step, ps.RecentFinalized, wantFinalized)
		}
	}
	s.NotifyBlock(map[string]int{"peerA": 3}, map[string]int{"peerA": 5})
	check("first block", 0.05*3, 0.0001*5)

	s.NotifyBlock(map[string]int{"peerA": 10}, nil)
	check("second block", 0.95*0.15+0.05*10, 0.9999*0.0005)

	s.NotifyBlock(nil, nil)
	check("block without peerA", 0.95*0.6425, 0.9999*0.9999*0.0005)
}

// TestNotifyRequestResultEMA verifies the latency EMA: the first reply seeds
// it, later samples blend in with latencyEMAAlpha, and after a silence that
// takes the activity below latencyResetThreshold, the next reply seeds it
// again instead of blending into the old average.
func TestNotifyRequestResultEMA(t *testing.T) {
	s := newStats("peerA")
	check := func(step string, want time.Duration) {
		t.Helper()
		if got := s.GetAllPeerStats()["peerA"].RequestLatencyEMA; got < want-time.Microsecond || got > want+time.Microsecond {
			t.Fatalf("%s: EMA %v, want %v", step, got, want)
		}
	}
	s.NotifyRequestResult("peerA", 100*time.Millisecond, false)
	check("first reply", 100*time.Millisecond)

	s.NotifyBlock(nil, nil)
	s.NotifyRequestResult("peerA", time.Second, false)
	check("second reply", 109*time.Millisecond) // 0.99*100ms + 0.01*1s

	// After two active blocks, activity falls below the reset threshold in
	// 236 empty blocks.
	for i := 0; i < 400; i++ {
		s.NotifyBlock(nil, nil)
	}
	s.NotifyRequestResult("peerA", 300*time.Millisecond, false)
	check("reply after silence", 300*time.Millisecond)

	// A timeout before the next block blends in.
	s.NotifyRequestResult("peerA", 5*time.Second, true)
	check("timeout after the reply", 347*time.Millisecond) // 0.99*300ms + 0.01*5s
}

// TestLatencyActivity verifies the activity that gates latency protection: a
// block counts once however many replies it has, timeouts don't count (but do
// set the EMA), and a peer with a reply in every block needs 16 blocks to
// reach MinLatencyActivity, which one block without a reply then takes away.
func TestLatencyActivity(t *testing.T) {
	s := newStats("burst", "timeout", "steady")
	for i := 0; i < 100; i++ {
		s.NotifyRequestResult("burst", 50*time.Millisecond, false)
		s.NotifyRequestResult("timeout", 5*time.Second, true)
	}
	s.NotifyRequestResult("steady", 50*time.Millisecond, false)
	s.NotifyBlock(nil, nil)

	stats := s.GetAllPeerStats()
	if burst, single := stats["burst"].LatencyActivity, stats["steady"].LatencyActivity; burst != single {
		t.Fatalf("100 replies in a block gave activity %v, one reply %v", burst, single)
	}
	if got := stats["timeout"]; got.LatencyActivity != 0 || got.RequestLatencyEMA != 5*time.Second {
		t.Fatalf("after timeouts: activity %v, EMA %v; want 0, 5s", got.LatencyActivity, got.RequestLatencyEMA)
	}
	for i := 1; i < 16; i++ {
		if got := s.GetAllPeerStats()["steady"].LatencyActivity; got >= MinLatencyActivity {
			t.Fatalf("activity %v reached the gate after %d blocks", got, i)
		}
		s.NotifyRequestResult("steady", 50*time.Millisecond, false)
		s.NotifyBlock(nil, nil)
	}
	if got := s.GetAllPeerStats()["steady"].LatencyActivity; got < MinLatencyActivity {
		t.Fatalf("activity after 16 active blocks: got %v, want >= %v", got, MinLatencyActivity)
	}
	s.NotifyBlock(nil, nil)
	if got := s.GetAllPeerStats()["steady"].LatencyActivity; got >= MinLatencyActivity {
		t.Fatalf("activity after an empty block: got %v, want < %v", got, MinLatencyActivity)
	}
}

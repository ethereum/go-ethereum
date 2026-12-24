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

package v5wire

import (
	"testing"

	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/p2p/enode"
)

func testHandshakeID(i int) enode.ID {
	var id enode.ID
	id[0] = byte(i)
	id[1] = byte(i >> 8)
	id[2] = byte(i >> 16)
	return id
}

func checkHandshakeIndex(t *testing.T, sc *SessionCache) {
	t.Helper()
	if sc.handshakeOrder.Len() != len(sc.handshakes) || len(sc.handshakeElems) != len(sc.handshakes) {
		t.Fatalf("index out of sync: map=%d elems=%d order=%d", len(sc.handshakes), len(sc.handshakeElems), sc.handshakeOrder.Len())
	}
}

// Pending handshake challenges are capped, and the oldest one is evicted first.
func TestSessionCacheHandshakeLimit(t *testing.T) {
	clock := new(mclock.Simulated)
	sc := NewSessionCache(1024, clock)
	addr := "127.0.0.1:30303"

	for i := 0; i < maxPendingHandshakes+10; i++ {
		sc.storeSentHandshake(testHandshakeID(i), addr, &Whoareyou{})
		clock.Run(1)
	}
	if len(sc.handshakes) != maxPendingHandshakes {
		t.Fatalf("pending handshakes = %d, want %d", len(sc.handshakes), maxPendingHandshakes)
	}
	checkHandshakeIndex(t, sc)
	for i := 0; i < 10; i++ {
		if sc.getHandshake(testHandshakeID(i), addr) != nil {
			t.Fatalf("oldest handshake %d was not evicted", i)
		}
	}
	if sc.getHandshake(testHandshakeID(10), addr) == nil {
		t.Fatal("handshake 10 should still be stored")
	}
	if sc.getHandshake(testHandshakeID(maxPendingHandshakes+9), addr) == nil {
		t.Fatal("newest handshake should be stored")
	}
}

// Re-sending a challenge to the same node moves it to the newest position
// instead of adding a second entry.
func TestSessionCacheHandshakeReplace(t *testing.T) {
	clock := new(mclock.Simulated)
	sc := NewSessionCache(1024, clock)
	addr := "127.0.0.1:30303"

	sc.storeSentHandshake(testHandshakeID(0), addr, &Whoareyou{})
	for i := 1; i < maxPendingHandshakes; i++ {
		clock.Run(1)
		sc.storeSentHandshake(testHandshakeID(i), addr, &Whoareyou{})
	}
	// Refresh handshake 0, then add one more. Handshake 1 is now the oldest.
	clock.Run(1)
	sc.storeSentHandshake(testHandshakeID(0), addr, &Whoareyou{})
	clock.Run(1)
	sc.storeSentHandshake(testHandshakeID(maxPendingHandshakes), addr, &Whoareyou{})

	checkHandshakeIndex(t, sc)
	if len(sc.handshakes) != maxPendingHandshakes {
		t.Fatalf("pending handshakes = %d, want %d", len(sc.handshakes), maxPendingHandshakes)
	}
	if sc.getHandshake(testHandshakeID(0), addr) == nil {
		t.Fatal("refreshed handshake 0 was evicted")
	}
	if sc.getHandshake(testHandshakeID(1), addr) != nil {
		t.Fatal("handshake 1 should have been evicted as the oldest")
	}
}

// Expired challenges are removed, and deleting a challenge keeps the
// expiry order of the remaining ones.
func TestSessionCacheHandshakeExpiry(t *testing.T) {
	clock := new(mclock.Simulated)
	sc := NewSessionCache(1024, clock)
	addr := "127.0.0.1:30303"

	for i := 0; i < 5; i++ {
		sc.storeSentHandshake(testHandshakeID(i), addr, &Whoareyou{})
		clock.Run(handshakeTimeout / 4)
	}
	sc.deleteHandshake(testHandshakeID(1), addr)
	checkHandshakeIndex(t, sc)

	// Handshake 0 was sent a full timeout ago, handshakes 2..4 are newer.
	clock.Run(handshakeTimeout - 4*(handshakeTimeout/4) + 1)
	sc.handshakeGC()
	if sc.getHandshake(testHandshakeID(0), addr) != nil {
		t.Fatal("handshake 0 should have expired")
	}
	for i := 2; i < 5; i++ {
		if sc.getHandshake(testHandshakeID(i), addr) == nil {
			t.Fatalf("handshake %d expired too early", i)
		}
	}
	checkHandshakeIndex(t, sc)

	clock.Run(handshakeTimeout)
	sc.handshakeGC()
	if len(sc.handshakes) != 0 {
		t.Fatalf("%d handshakes left after expiry", len(sc.handshakes))
	}
	checkHandshakeIndex(t, sc)
}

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

// Package peerstats keeps per-peer quality scores, which the peer dropper uses
// to protect useful peers from random disconnection.
//
// A peer has an entry only between NotifyPeerConnect and NotifyPeerDrop. Other
// signals update existing entries and are ignored for unknown peers, so a late
// signal can't recreate the entry of a peer that has disconnected.
package peerstats

import (
	"sync"
)

const (
	// EMA smoothing factor for per-block inclusion rate.
	emaAlpha = 0.05
	// EMA smoothing factor for per-block finalization rate. Very slow on
	// purpose: finalization is permanent, and the score should reflect
	// sustained contribution over long windows, not recent bursts.
	// Half-life ≈ 6930 chain heads (~23 hours on 12s blocks).
	finalizedEMAAlpha = 0.0001
)

// PeerStats holds the scores of a peer.
type PeerStats struct {
	RecentFinalized float64 // EMA of per-block finalization credits (slow)
	RecentIncluded  float64 // EMA of per-block inclusions (fast)
}

// peerStats is the internal mutable state per peer.
type peerStats struct {
	recentFinalized float64
	recentIncluded  float64
}

// Stats tracks the scores of the connected peers.
type Stats struct {
	mu    sync.Mutex
	peers map[string]*peerStats
}

// New creates an empty Stats.
func New() *Stats {
	return &Stats{peers: make(map[string]*peerStats)}
}

// NotifyPeerConnect starts tracking a peer. A peer that is already tracked
// keeps its stats.
func (s *Stats) NotifyPeerConnect(peer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.peers[peer] == nil {
		s.peers[peer] = &peerStats{}
	}
}

// NotifyBlock updates the per-block scores of the tracked peers: inclusions
// counts each peer's transactions in the head block, finalized its transactions
// finalized since the last call. A peer missing from a map scores zero for the
// block.
func (s *Stats) NotifyBlock(inclusions, finalized map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for peer, ps := range s.peers {
		ps.recentIncluded = (1-emaAlpha)*ps.recentIncluded + emaAlpha*float64(inclusions[peer])
		ps.recentFinalized = (1-finalizedEMAAlpha)*ps.recentFinalized + finalizedEMAAlpha*float64(finalized[peer])
	}
}

// NotifyPeerDrop stops tracking a peer and forgets its stats.
func (s *Stats) NotifyPeerDrop(peer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.peers, peer)
}

// GetAllPeerStats returns a snapshot of the stats of all tracked peers.
func (s *Stats) GetAllPeerStats() map[string]PeerStats {
	s.mu.Lock()
	defer s.mu.Unlock()

	result := make(map[string]PeerStats, len(s.peers))
	for id, ps := range s.peers {
		result[id] = PeerStats{
			RecentFinalized: ps.recentFinalized,
			RecentIncluded:  ps.recentIncluded,
		}
	}
	return result
}

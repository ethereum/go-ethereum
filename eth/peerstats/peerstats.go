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
	"time"
)

const (
	// EMA smoothing factor for per-block inclusion rate.
	emaAlpha = 0.05
	// EMA smoothing factor for per-block finalization rate. Very slow on
	// purpose: finalization is permanent, and the score should reflect
	// sustained contribution over long windows, not recent bursts.
	// Half-life ≈ 6930 chain heads (~23 hours on 12s blocks).
	finalizedEMAAlpha = 0.0001
	// EMA smoothing factor for the request latency. Slow on purpose, so a
	// short burst doesn't move the score (half-life ~69 samples).
	latencyEMAAlpha = 0.01
	// EMA smoothing factor for the latency activity, the fraction of recent
	// blocks in which a peer made an accepted delivery (half-life ~50 blocks,
	// ~10 minutes).
	latencyActivityAlpha = 0.014
	// MinLatencyActivity is the activity a peer needs for its latency to count
	// for protection: an accepted delivery in about one block in five. A block
	// counts once however many deliveries it has, so reaching it takes at
	// least 16 active blocks, and the peer loses it when the deliveries stop.
	MinLatencyActivity = 0.2
	// latencyResetThreshold is the activity below which a peer's latency
	// average starts over: its next reply seeds it again. A new peer starts
	// below it, and a silent one falls below it ~75 minutes after losing
	// eligibility, so a fast average from an earlier active period can't be
	// re-armed by rebuilding activity alone.
	latencyResetThreshold = 0.001
)

// PeerStats holds the scores of a peer.
type PeerStats struct {
	RecentFinalized   float64       // EMA of per-block finalization credits (slow)
	RecentIncluded    float64       // EMA of per-block inclusions (fast)
	RequestLatencyEMA time.Duration // EMA of tx request latency (slow), a timeout counts as the timeout
	LatencyActivity   float64       // EMA of blocks with an accepted delivery, gates latency protection
}

// peerStats is the internal mutable state per peer.
type peerStats struct {
	recentFinalized    float64
	recentIncluded     float64
	requestLatencyEMA  time.Duration
	latencyActivity    float64
	deliveredThisBlock bool // accepted delivery since the last NotifyBlock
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

		// Count a block with deliveries once, so a burst can't buy eligibility.
		sample := 0.0
		if ps.deliveredThisBlock {
			sample = 1.0
		}
		ps.latencyActivity = (1-latencyActivityAlpha)*ps.latencyActivity + latencyActivityAlpha*sample
		ps.deliveredThisBlock = false
	}
}

// NotifyRequestResult records the outcome of a tx request: the latency of a
// reply with accepted txs, or the timeout if the request timed out. Both update
// the latency EMA, but only replies count as activity, so a peer can't become
// eligible for protection by timing out.
func (s *Stats) NotifyRequestResult(peer string, latency time.Duration, timeout bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ps := s.peers[peer]
	if ps == nil {
		return
	}
	if ps.latencyActivity < latencyResetThreshold && !ps.deliveredThisBlock {
		// A peer without recent replies, new or back from a long silence,
		// restarts its average from each sample until its next reply.
		ps.requestLatencyEMA = latency
	} else {
		ps.requestLatencyEMA = time.Duration(
			float64(ps.requestLatencyEMA)*(1-latencyEMAAlpha) +
				float64(latency)*latencyEMAAlpha,
		)
	}
	if !timeout {
		ps.deliveredThisBlock = true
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
			RecentFinalized:   ps.recentFinalized,
			RecentIncluded:    ps.recentIncluded,
			RequestLatencyEMA: ps.requestLatencyEMA,
			LatencyActivity:   ps.latencyActivity,
		}
	}
	return result
}

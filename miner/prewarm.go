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

package miner

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
)

const (
	// chainHeadChanSize is the size of the channel listening to ChainHeadEvent.
	chainHeadChanSize = 10

	// prewarmDelay gives the pool time to reset to a new head, and a payload
	// requested on the head's import time to start first.
	prewarmDelay = 500 * time.Millisecond
)

var (
	prewarmMaxAge = time.Minute // older heads are ones the node is catching up on

	prewarmTimer   = metrics.NewRegisteredTimer("miner/prewarm/time", nil)
	prewarmSkipped = metrics.NewRegisteredMeter("miner/prewarm/skipped", nil)
)

// prewarmLoop builds the pending block on new heads (Config.Prewarm), so that
// the shared caches hold much of the state the next payload on the head will
// read. It is best effort: the payload's attributes and the pool can differ by
// then. It builds on the latest head only, one build at a time.
func (miner *Miner) prewarmLoop(heads chan core.ChainHeadEvent, sub event.Subscription) {
	defer close(miner.prewarmDone)

	var (
		next  *types.Header // the latest head that arrived during a build
		build mclock.Timer  // the build scheduled or running, nil if none
		done  = make(chan struct{}, 1)
	)
	schedule := func(head *types.Header) {
		build = miner.clock.AfterFunc(prewarmDelay, func() {
			miner.prewarm(head)
			done <- struct{}{}
		})
	}
	// stop unsubscribes before it waits for a running build, so that the
	// chain's head feed never waits on the loop.
	stop := func() {
		sub.Unsubscribe()
		if build != nil && !build.Stop() {
			<-done
		}
	}
	for {
		select {
		case ev := <-heads:
			if build == nil {
				schedule(ev.Header)
			} else {
				next = ev.Header
			}
		case <-done:
			// Build on the latest of the heads that arrived meanwhile.
			for drained := false; !drained; {
				select {
				case ev := <-heads:
					next = ev.Header
				default:
					drained = true
				}
			}
			build = nil
			if next != nil {
				schedule(next)
				next = nil
			}
		case <-sub.Err():
			stop()
			return
		case <-miner.prewarmQuit:
			stop()
			return
		}
	}
}

// prewarm builds the pending block on head, unless head is too old to be built
// on, is no longer the chain's current one, has its pending block already, or a
// payload builds on it.
func (miner *Miner) prewarm(head *types.Header) {
	if time.Since(time.Unix(int64(head.Time), 0)) > prewarmMaxAge {
		prewarmSkipped.Mark(1)
		return
	}
	hash := head.Hash()
	if current := miner.chain.CurrentHeader(); current == nil || current.Hash() != hash {
		prewarmSkipped.Mark(1)
		return // a newer head is queued, or the chain was rewound
	}
	if parent := miner.payloadParent.Load(); parent != nil && *parent == hash {
		prewarmSkipped.Mark(1)
		return
	}
	if miner.pending.resolve(hash) != nil {
		prewarmSkipped.Mark(1)
		return // a request for the pending block built it already
	}
	start := time.Now()
	pending := miner.getPending()
	if pending == nil {
		return
	}
	prewarmTimer.UpdateSince(start)
	log.Debug("Prewarmed the pending block", "number", pending.block.Number(), "parent", pending.block.ParentHash(),
		"txs", len(pending.block.Transactions()), "gas", pending.block.GasUsed(),
		"elapsed", common.PrettyDuration(time.Since(start)))
}

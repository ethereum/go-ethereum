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
	"context"
	"math/big"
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

	// prebuildWorkers is the least number of workers filling the prewarm's
	// build: only the parallel fill records the executions it keeps.
	prebuildWorkers = 2

	// defaultPayloadGap is the time from a parent's to its payload's that the
	// prewarm guesses before any payload: a slot.
	defaultPayloadGap = 12
)

var (
	prewarmMaxAge = time.Minute // older heads are ones the node is catching up on

	prewarmTimer   = metrics.NewRegisteredTimer("miner/prewarm/time", nil)
	prewarmSkipped = metrics.NewRegisteredMeter("miner/prewarm/skipped", nil)
)

// prewarmLoop builds the block that may follow each new head (Config.Prewarm),
// so that the shared caches hold much of the state the next payload on the
// head will read, and the payload's builds can apply the executions of its
// transactions instead of executing them (keptSet). It is best effort: the
// payload's attributes and the pool can differ by then. It builds on the
// latest head only, one build at a time.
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

// prewarm builds the next block on head, unless head is too old to be built
// on, is no longer the chain's current one, or a payload builds on it.
func (miner *Miner) prewarm(head *types.Header) {
	hash := head.Hash()
	if current := miner.chain.CurrentHeader(); current == nil || current.Hash() != hash {
		prewarmSkipped.Mark(1)
		return // a newer head is queued, or the chain was rewound
	}
	// The executions kept on an earlier head serve no build on this one.
	if kept := miner.kept.Load(); kept != nil && kept.header.ParentHash != hash {
		miner.kept.CompareAndSwap(kept, nil)
	}
	if time.Since(time.Unix(int64(head.Time), 0)) > prewarmMaxAge {
		prewarmSkipped.Mark(1)
		return
	}
	if parent := miner.payloadParent.Load(); parent != nil && *parent == hash {
		prewarmSkipped.Mark(1)
		return
	}
	start := time.Now()
	built := miner.prebuild(head)
	if built.err != nil {
		log.Debug("Failed to build the next block ahead", "parent", hash, "err", built.err)
		return
	}
	prewarmTimer.UpdateSince(start)
	log.Debug("Built the next block ahead", "number", built.block.Number(), "parent", hash,
		"txs", len(built.block.Transactions()), "gas", built.block.GasUsed(),
		"elapsed", common.PrettyDuration(time.Since(start)))
}

// prebuild builds the block that may follow head, with the header the next
// payload on head likely gets, and keeps the executions of its transactions
// for the payload's builds (keptSet.usable). The block itself is dropped.
func (miner *Miner) prebuild(head *types.Header) *newPayloadResult {
	var (
		next        = miner.nextPayload()
		number      = new(big.Int).Add(head.Number, common.Big1)
		timestamp   = head.Time + next.gap
		withdrawals types.Withdrawals
		slotNum     *uint64
	)
	if miner.chainConfig.IsShanghai(number, timestamp) {
		withdrawals = types.Withdrawals{}
	}
	if miner.chainConfig.IsAmsterdam(number, timestamp) {
		var n uint64
		if head.SlotNumber != nil {
			n = *head.SlotNumber + 1
		}
		slotNum = &n
	}
	return miner.generateWork(context.Background(), &generateParams{
		timestamp:   timestamp,
		forceTime:   true,
		parentHash:  head.Hash(),
		coinbase:    next.feeRecipient,
		withdrawals: withdrawals,
		slotNum:     slotNum,
		keep:        true,
	}, false)
}

// nextPayload is what the payloads so far tell about the next one.
type nextPayload struct {
	gap          uint64         // the shortest time from a parent's to its payload's
	feeRecipient common.Address // the latest payload's
}

// nextPayload returns what the payloads so far tell about the next one, and
// before any, a slot's gap and the pending block's fee recipient.
func (miner *Miner) nextPayload() nextPayload {
	if next := miner.lastPayload.Load(); next != nil {
		return *next
	}
	return nextPayload{gap: defaultPayloadGap, feeRecipient: miner.config.PendingFeeRecipient}
}

// notePayload records what the payload of args tells about the next one. The
// Engine API requests payloads one at a time, so it has one caller at a time.
func (miner *Miner) notePayload(args *BuildPayloadArgs) {
	parent := miner.chain.GetHeaderByHash(args.Parent)
	if parent == nil || args.Timestamp <= parent.Time {
		return
	}
	next := nextPayload{gap: args.Timestamp - parent.Time, feeRecipient: args.FeeRecipient}
	if last := miner.lastPayload.Load(); last != nil {
		next.gap = min(next.gap, last.gap)
	}
	miner.lastPayload.Store(&next)
}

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

package framepool

import (
	"container/heap"
	"maps"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// Reset revalidates all pending prefixes against the new head, then tries
// displaced transactions in block order. Admissions wait; readers don't.
func (p *FramePool) Reset(_, newHead *types.Header) {
	// Subscribers may read the pool or submit transactions, so notify them
	// only after releasing both locks.
	var inserted []*types.Transaction
	defer func() {
		if len(inserted) > 0 {
			p.insertFeed.Send(core.NewTxsEvent{Txs: inserted})
		}
	}()
	p.simLock.Lock()
	defer p.simLock.Unlock()
	start := time.Now()
	defer func() { resettimeHist.Update(time.Since(start).Nanoseconds()) }()
	if newHead == nil {
		newHead = p.chain.CurrentBlock()
	}
	p.lock.Lock()
	if p.closed {
		p.lock.Unlock()
		return
	}
	snapshot := slices.Clone(p.evict)
	p.lock.Unlock()

	// Run each prefix on a disposable copy, never on the pool's read state.
	statedb, err := p.chain.StateAt(newHead.Root, newHead.Number, newHead.Time)
	if err != nil {
		log.Error("Failed to reset framepool state", "err", err)
		p.lock.Lock()
		p.unreconciled = true
		p.lock.Unlock()
		return
	}
	reinject := p.recoverable(p.head.Load(), newHead, statedb)
	var resimulated int64
	results := make([]*simResult, len(snapshot))
	for i, entry := range snapshot {
		if entry.prefix.ExpiryFrame >= 0 && entry.prefix.ExpiryDeadline < newHead.Time {
			continue
		}
		if p.validatePolicy(entry.tx, newHead) != nil {
			continue
		}
		// Immutable signatures were checked at admission. A nil result
		// means the prefix failed on this head.
		resimulated++
		results[i], _ = p.simulate(newHead, statedb.Copy(), entry.tx, entry.prefix)
	}
	resetresimulatedMeter.Mark(resimulated)
	baseFee := eip1559.CalcBaseFee(p.chain.Config(), newHead)

	p.lock.Lock()
	before := len(p.txs)
	for i, entry := range snapshot {
		// Clear, Close and SetGasTip may have removed this entry.
		if p.all[entry.tx.Hash()] == entry && results[i] == nil {
			p.remove(entry, true)
		}
	}
	// The prefix fixes the payer and max fee at admission. Only the
	// classification as a coded paymaster can change under us.
	for _, usage := range p.payers {
		usage.coded = 0
	}
	for i, entry := range snapshot {
		if p.all[entry.tx.Hash()] != entry {
			continue
		}
		entry.simResult = results[i]
		entry.effectiveTip = entry.tx.EffectiveGasTipValue(baseFee)
		if entry.codedPaymaster {
			p.payers[entry.payer].coded++
		}
	}
	heap.Init(&p.evict)

	// Only sort the transactions of payers that exceed a limit. Drop
	// their lowest priorities until the entire remaining prefix fits.
	for _, entry := range p.txs {
		usage := p.payers[entry.payer]
		if !usage.overLimit(entry.payerBalance) {
			continue
		}
		for _, victim := range slices.SortedFunc(maps.Values(usage.txs), compareEviction) {
			p.remove(victim, true)
			if !usage.overLimit(entry.payerBalance) {
				break
			}
		}
	}
	p.state, p.baseFee = statedb, baseFee
	p.head.Store(newHead)
	p.unreconciled = false
	p.updateMetrics()
	removed := before - len(p.txs)
	p.lock.Unlock()
	evictedMeter.Mark(int64(removed))
	log.Debug("Reset framepool", "head", newHead.Number, "resimulated", resimulated, "removed", removed)

	// These transactions came from displaced blocks, not an eviction history.
	// Reset still holds the simulation lock for the shared admission path.
	inserted = reinject[:0]
	for _, tx := range reinject {
		if err := p.add(tx, true); err != nil {
			rejectedMeter.Mark(1)
		} else {
			inserted = append(inserted, tx)
		}
	}
	resetreinjectedMeter.Mark(int64(len(inserted)))
}

// recoverable returns displaced transactions in block order. Stop at 64
// blocks on either branch and skip recovery if history is missing.
func (p *FramePool) recoverable(oldHead, newHead *types.Header, statedb *state.StateDB) []*types.Transaction {
	if oldHead == nil || oldHead.Hash() == newHead.ParentHash {
		return nil
	}
	type branch struct {
		hash   common.Hash
		number uint64
		blocks []*types.Block
	}
	old := branch{hash: oldHead.Hash(), number: oldHead.Number.Uint64()}
	next := branch{hash: newHead.Hash(), number: newHead.Number.Uint64()}
	for old.hash != next.hash {
		side := &next
		if old.number > next.number {
			side = &old
		}
		if len(side.blocks) == 64 || side.number == 0 {
			return nil
		}
		block := p.chain.GetBlock(side.hash, side.number)
		if block == nil {
			return nil
		}
		side.blocks = append(side.blocks, block)
		side.hash = block.ParentHash()
		side.number--
	}
	if len(old.blocks) == 0 {
		return nil
	}
	included := make(map[common.Hash]bool)
	for _, block := range next.blocks {
		for _, tx := range block.Transactions() {
			if tx.Type() == types.FrameTxType {
				included[tx.Hash()] = true
			}
		}
	}
	// Only retry the oldest eligible transaction per sender. EIP-6780
	// allows a sender to repeat nonce zero. Bound work under simLock.
	var selected []*types.Transaction
	seen := make(map[common.Address]bool)
	for _, block := range slices.Backward(old.blocks) {
		for _, tx := range block.Transactions() {
			if tx.Type() != types.FrameTxType || included[tx.Hash()] {
				continue
			}
			sender := *tx.FrameSender()
			if seen[sender] || tx.Nonce() != statedb.GetNonce(sender) {
				continue
			}
			seen[sender] = true
			selected = append(selected, tx)
			if uint64(len(selected)) == p.config.GlobalSlots {
				return selected
			}
		}
	}
	return selected
}

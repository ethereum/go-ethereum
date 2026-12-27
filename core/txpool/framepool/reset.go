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
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// Reset revalidates every pending prefix against the new head, then offers the
// transactions of displaced blocks to the pool. Admissions wait; readers don't.
func (p *FramePool) Reset(_, newHead *types.Header) {
	// Displaced transactions are admitted like new ones, once the simulation
	// lock is released.
	var reinject []*types.Transaction
	defer func() { p.Add(reinject, false) }()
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
		// Expiry depends on the observed timestamp alone, even across a reorg.
		for _, entry := range p.txs {
			if entry.prefix.expired(newHead.Time) {
				p.remove(entry, true)
				evictedMeter.Mark(1)
			}
		}
		p.updateMetrics()
		p.lock.Unlock()
		return
	}
	var resimulated int64
	invalid := snapshot[:0]
	for _, entry := range snapshot {
		if entry.prefix.expired(newHead.Time) || p.validatePolicy(entry.tx, newHead) != nil {
			invalid = append(invalid, entry)
			continue
		}
		// The protocol proofs were verified at admission. Replay only the
		// state-dependent checks, including the sender's full fee budget.
		resimulated++
		if err := p.simulate(newHead, statedb.Copy(), entry.tx, entry.prefix); err != nil {
			invalid = append(invalid, entry)
		}
	}
	resetresimulatedMeter.Mark(resimulated)
	// After the simulations, which copy this state: the nonces read stay cached in it.
	reinject = p.displaced(p.head.Load(), newHead, statedb)
	baseFee := eip1559.CalcBaseFee(p.chain.Config(), newHead)

	p.lock.Lock()
	before := len(p.txs)
	for _, entry := range invalid {
		// Clear, Close and SetGasTip may have removed this entry.
		if p.txs[entry.sender] == entry {
			p.remove(entry, true)
		}
	}
	for _, entry := range p.txs {
		entry.effectiveTip = entry.tx.EffectiveGasTipValue(baseFee)
	}
	heap.Init(&p.evict)
	p.state, p.baseFee = statedb, baseFee
	p.head.Store(newHead)
	p.unreconciled = false
	p.updateMetrics()
	removed := before - len(p.txs)
	p.lock.Unlock()
	evictedMeter.Mark(int64(removed))
	log.Debug("Reset framepool", "head", newHead.Number, "resimulated", resimulated, "removed", removed, "displaced", len(reinject))
}

// displaced returns the frame transactions of the blocks that a reorg from
// oldHead to newHead takes off the chain, in block order: those whose nonce is
// their sender's at the new head, and at most one per slot of the pool. Like
// the other pools it gives up when the heads are more than 64 blocks apart.
func (p *FramePool) displaced(oldHead, newHead *types.Header, statedb *state.StateDB) []*types.Transaction {
	oldNum, newNum := oldHead.Number.Uint64(), newHead.Number.Uint64()
	if oldHead.Hash() == newHead.ParentHash || max(oldNum, newNum)-min(oldNum, newNum) > 64 {
		return nil
	}
	var (
		blocks []*types.Block
		rem    = p.chain.GetBlock(oldHead.Hash(), oldNum)
		add    = p.chain.GetBlock(newHead.Hash(), newNum)
	)
	// Step the higher branch down until both meet or a block is missing. The
	// old branch only passes blocks that are off the new chain.
	for rem != nil && add != nil && rem.Hash() != add.Hash() {
		if rem.NumberU64() < add.NumberU64() {
			add = p.chain.GetBlock(add.ParentHash(), add.NumberU64()-1)
		} else {
			blocks = append(blocks, rem)
			rem = p.chain.GetBlock(rem.ParentHash(), rem.NumberU64()-1)
		}
	}
	var txs []*types.Transaction
	for _, block := range slices.Backward(blocks) {
		for _, tx := range block.Transactions() {
			if tx.Type() != types.FrameTxType || tx.Nonce() != statedb.GetNonce(*tx.FrameSender()) {
				continue
			}
			if txs = append(txs, tx); uint64(len(txs)) == p.config.GlobalSlots {
				return txs
			}
		}
	}
	return txs
}

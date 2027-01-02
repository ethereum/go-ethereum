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
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/internal/telemetry"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// copy returns a copy of env that can take transactions or be sealed without
// affecting env. It has its own EVM, which discard releases, and no prefetcher.
func (env *environment) copy(miner *Miner) *environment {
	statedb := env.state.Copy()
	header := types.CopyHeader(env.header)
	return &environment{
		signer:      env.signer,
		state:       statedb,
		tcount:      env.tcount,
		size:        env.size,
		gasPool:     env.gasPool.Snapshot(),
		coinbase:    env.coinbase,
		evm:         miner.newEVM(header, statedb, env.coinbase),
		header:      header,
		txs:         slices.Clone(env.txs),
		receipts:    copyReceipts(env.txs, env.receipts, statedb),
		sidecars:    slices.Clone(env.sidecars),
		blobs:       env.blobs,
		bal:         env.bal.Copy(),
		revertedTxs: slices.Clone(env.revertedTxs),
		revertedIdx: slices.Clone(env.revertedIdx),
		witness:     statedb.Witness(),
		incomplete:  env.incomplete,
	}
}

// copyReceipts copies the receipts of txs for statedb, a copy of their block's
// state. As core.MakeReceipt does, it gives each receipt the state's logs of
// its transaction.
func copyReceipts(txs []*types.Transaction, receipts []*types.Receipt, statedb *state.StateDB) []*types.Receipt {
	cpy := make([]*types.Receipt, len(receipts))
	for i, receipt := range receipts {
		r := *receipt
		if len(r.Logs) > 0 {
			r.Logs = statedb.GetLogs(txs[i].Hash())
		}
		cpy[i] = &r
	}
	return cpy
}

// dropIncluded trims the pending lists of the senders whose transactions env's
// block holds or tried: it drops the nonces below the sender's nonce in the
// block's state, and stops at the lowest nonce at or above it that failed in
// the block after the sender's last transaction there. So the block tries no
// transaction, nor a replacement of it, twice for the same nonce of its sender.
// It returns the replacements it drops.
func (env *environment) dropIncluded(lists ...map[common.Address][]*txpool.LazyTransaction) []common.Hash {
	type (
		nonces struct {
			next, failed uint64 // the block can take the sender's nonces [next, failed)
			after        int    // the position after the sender's last transaction
		}
		slot struct {
			from  common.Address
			nonce uint64
		}
	)
	var (
		senders = make(map[common.Address]*nonces)
		tried   = make(map[slot]common.Hash, len(env.txs)+len(env.revertedTxs))
	)
	sender := func(tx *types.Transaction) *nonces {
		from, _ := types.Sender(env.signer, tx) // cached since the block took or tried it
		tried[slot{from, tx.Nonce()}] = tx.Hash()
		s := senders[from]
		if s == nil {
			s = &nonces{next: env.state.GetNonce(from), failed: math.MaxUint64}
			senders[from] = s
		}
		return s
	}
	for i, tx := range env.txs {
		sender(tx).after = i + 1
	}
	for i, tx := range env.revertedTxs {
		if s := sender(tx); tx.Nonce() >= s.next && int(env.revertedIdx[i]) >= s.after {
			s.failed = min(s.failed, tx.Nonce())
		}
	}
	var replacements []common.Hash
	for _, pending := range lists {
		for from, list := range pending {
			s := senders[from]
			if s == nil {
				continue
			}
			first := 0
			for first < len(list) && list[first].Nonce < s.next {
				first++
			}
			last := first
			for last < len(list) && list[last].Nonce < s.failed {
				last++
			}
			for _, ltx := range slices.Concat(list[:first], list[last:]) {
				if hash, ok := tried[slot{from, ltx.Nonce}]; ok && hash != ltx.Hash {
					replacements = append(replacements, ltx.Hash)
				}
			}
			if first == last {
				delete(pending, from)
			} else {
				pending[from] = list[first:last]
			}
		}
	}
	return replacements
}

// leftOut returns those of candidates that env's block has no room for, though
// they pay a higher tip than a transaction it holds: than one with blobs, if
// they lack room for theirs. The candidates are the first transactions of their
// senders before a fill, which took or tried those after the block's first txs
// and revertedTxs.
func (miner *Miner) leftOut(env *environment, candidates []*txpool.LazyTransaction, txs, revertedTxs int) (left []common.Hash) {
	var (
		gas     = env.gasPool.Available(miner.chainConfig.IsAmsterdam(env.header.Number, env.header.Time))
		blobGas uint64
		out     []*txpool.LazyTransaction
	)
	if miner.chainConfig.IsCancun(env.header.Number, env.header.Time) {
		blobGas = uint64(max(0, miner.maxBlobsPerBlock(env.header.Time)-env.blobs)) * params.BlobTxBlobGasPerBlob
	}
	for _, ltx := range candidates {
		if ltx.Gas <= gas && ltx.BlobGas <= blobGas {
			if ltx.BlobGas > 0 {
				continue // the pool would have to read it for its size
			}
			if tx := ltx.Resolve(); tx == nil || env.txFitsSize(tx) {
				continue
			}
		}
		out = append(out, ltx)
	}
	if len(out) == 0 {
		return nil
	}
	tried := make(map[common.Hash]struct{})
	for _, tx := range slices.Concat(env.txs[txs:], env.revertedTxs[revertedTxs:]) {
		tried[tx.Hash()] = struct{}{}
	}
	var lowest, lowestBlob *uint256.Int // tips in the block
	for _, tx := range env.txs {
		tip := uint256.MustFromBig(tx.EffectiveGasTipValue(env.header.BaseFee))
		if lowest == nil || tip.Lt(lowest) {
			lowest = tip
		}
		if tx.Type() == types.BlobTxType && (lowestBlob == nil || tip.Lt(lowestBlob)) {
			lowestBlob = tip
		}
	}
	for _, ltx := range out {
		tip, than := ltx.GasTipCap, lowest
		if env.header.BaseFee != nil {
			if most := new(uint256.Int).Sub(ltx.GasFeeCap, uint256.MustFromBig(env.header.BaseFee)); most.Lt(tip) {
				tip = most
			}
		}
		if ltx.BlobGas > blobGas {
			than = lowestBlob
		}
		if _, ok := tried[ltx.Hash]; !ok && than != nil && tip.Gt(than) {
			left = append(left, ltx.Hash)
		}
	}
	return left
}

// generateOpenWork is generateWork that also returns a copy of the environment
// from before the seal, which appendWork can add transactions to.
func (miner *Miner) generateOpenWork(ctx context.Context, genParam *generateParams) (*newPayloadResult, *environment) {
	work, err := miner.fillWork(ctx, genParam, false)
	if err != nil {
		return &newPayloadResult{err: err}, nil
	}
	defer work.discard()

	open := work.copy(miner)
	result := miner.finishWork(ctx, work, genParam)
	if result.err != nil {
		open.discard()
		return result, nil
	}
	return result, open
}

// appendWork adds the pool's new transactions to the open environment env for
// at most budget, and seals a copy of env, which stays open. It returns a nil
// result if it added none, or if the payload was delivered (stop closed).
//
// It also returns the pending transactions that only a re-creation of the block
// can take: those that replace one the block holds or tried, and those that
// don't fit but pay more than one the block holds.
func (miner *Miner) appendWork(ctx context.Context, env *environment, genParam *generateParams, budget time.Duration, stop <-chan struct{}) (*newPayloadResult, []common.Hash) {
	if delivered(stop) {
		return nil, nil
	}
	interrupt := new(atomic.Int32)
	timer := time.AfterFunc(budget, func() {
		interrupt.Store(commitInterruptTimeout)
	})
	defer timer.Stop()

	before, reverted := env.tcount, len(env.revertedTxs)
	if err := miner.fillTransactions(ctx, interrupt, env); errors.Is(err, errBlockInterruptedByTimeout) {
		env.incomplete = true
	} else if err != nil {
		return &newPayloadResult{err: err}, nil
	}
	if delivered(stop) {
		return nil, nil
	}
	missed := append(env.replacements, miner.leftOut(env, env.candidates, before, reverted)...)
	env.replacements, env.candidates = nil, nil

	// A read error sticks to the open state, even if the fill took nothing.
	if err := env.state.Error(); err != nil {
		return &newPayloadResult{err: fmt.Errorf("%w: %v", errStateReadFailure, err)}, nil
	}
	if env.tcount == before {
		return nil, missed
	}
	// Hash the open state before copying it, so that each seal hashes only
	// what changed since the last one. Not on a partitioned binary tree, whose
	// code chunks stay after their account is deleted (SELFDESTRUCT before
	// Cancun): its root would depend on when the state was hashed.
	if env.state.Database().Type() != state.TypePBT {
		env.state.IntermediateRoot(env.evm.GetRules())
	}
	work := env.copy(miner)
	defer work.discard()
	return miner.finishWork(ctx, work, genParam), missed
}

// delivered reports whether the payload's stop channel is closed.
func delivered(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// runOpenBuildIteration is runBuildIteration that keeps the environment of the
// new block open if the payload takes the block. It returns the environment to
// add to from then on: the new one, or else open.
func (miner *Miner) runOpenBuildIteration(ctx context.Context, start time.Time, iteration int, payload *Payload, params *generateParams, open *environment) *environment {
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "miner.buildIteration",
		telemetry.IntAttribute("iteration", iteration),
	)
	var err error
	defer spanEnd(&err)

	r, env := miner.generateOpenWork(ctx, params)
	if err = r.err; err != nil {
		log.Info("Error while generating work", "id", payload.id, "err", err)
		if open != nil {
			open.incomplete = true
		}
		return open
	}
	accepted := payload.update(r, time.Since(start))
	span.SetAttributes(telemetry.BoolAttribute("update.accepted", accepted))
	if !accepted {
		if open != nil {
			open.incomplete = env.incomplete
		}
		env.discard()
		return open
	}
	if open != nil {
		open.discard()
	}
	return env
}

// runAppendIteration adds the pool's new transactions to the open environment
// for at most budget, and offers the sealed block to the payload. It returns
// the environment to add to from then on: open, or nil if adding failed.
//
// It also reports whether to re-create the block, for a transaction that only a
// re-creation can take and that isn't in missed. It adds those it finds to
// missed, so that each causes one re-creation, whether that takes it or not.
func (miner *Miner) runAppendIteration(ctx context.Context, start time.Time, budget time.Duration, payload *Payload, params *generateParams, open *environment, missed map[common.Hash]struct{}) (*environment, bool) {
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "miner.appendIteration")
	var err error
	defer spanEnd(&err)

	r, hashes := miner.appendWork(ctx, open, params, budget, payload.stop)
	known := len(missed)
	for _, hash := range hashes {
		missed[hash] = struct{}{}
	}
	recreate := len(missed) > known
	span.SetAttributes(telemetry.BoolAttribute("recreate", recreate))
	if r == nil {
		return open, recreate
	}
	if err = r.err; err != nil {
		// Drop open, which may hold transactions no sealed block has, or a
		// read error: add again after the next re-creation the payload takes.
		log.Info("Error while appending work", "id", payload.id, "err", err)
		open.discard()
		return nil, false
	}
	accepted := payload.update(r, time.Since(start))
	span.SetAttributes(telemetry.BoolAttribute("update.accepted", accepted))
	return open, recreate
}

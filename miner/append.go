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
		receipts:    copyReceipts(env.receipts, statedb),
		sidecars:    slices.Clone(env.sidecars),
		blobs:       env.blobs,
		bal:         env.bal.Copy(),
		revertedTxs: slices.Clone(env.revertedTxs),
		revertedIdx: slices.Clone(env.revertedIdx),
		witness:     statedb.Witness(),
	}
}

// copyReceipts copies the receipts for statedb, a copy of their block's state.
// As core.MakeReceipt does, it gives each receipt the state's logs of its
// transaction. They keep their block number, hash and time, which a receipt's
// logs share.
func copyReceipts(receipts []*types.Receipt, statedb *state.StateDB) []*types.Receipt {
	cpy := make([]*types.Receipt, len(receipts))
	for i, receipt := range receipts {
		r := *receipt
		if len(r.Logs) > 0 {
			l := r.Logs[0]
			r.Logs = statedb.GetLogs(r.TxHash, l.BlockNumber, l.BlockHash, l.BlockTimestamp)
		}
		cpy[i] = &r
	}
	return cpy
}

// dropIncluded trims the pending lists of the senders whose transactions env's
// block holds or tried: it drops the nonces below the sender's nonce in the
// block's state, and stops at the lowest nonce at or above it that failed in
// the block. So the block tries no transaction, nor a replacement of it, twice;
// a failed one and those after it wait for the next re-creation.
func (env *environment) dropIncluded(lists ...map[common.Address][]*txpool.LazyTransaction) {
	type nonces struct{ next, failed uint64 } // the sender's nonces the block can take: [next, failed)
	senders := make(map[common.Address]*nonces)
	sender := func(tx *types.Transaction) *nonces {
		from, _ := types.Sender(env.signer, tx) // cached since the block took or tried it
		s := senders[from]
		if s == nil {
			s = &nonces{next: env.state.GetNonce(from), failed: math.MaxUint64}
			senders[from] = s
		}
		return s
	}
	for _, tx := range env.txs {
		sender(tx)
	}
	for _, tx := range env.revertedTxs {
		if s := sender(tx); tx.Nonce() >= s.next {
			s.failed = min(s.failed, tx.Nonce())
		}
	}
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
			if first == last {
				delete(pending, from)
			} else {
				pending[from] = list[first:last]
			}
		}
	}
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
// at most budget, and seals a copy of env, which stays open. It returns nil if
// it added none, or if the payload was delivered (stop closed).
func (miner *Miner) appendWork(ctx context.Context, env *environment, genParam *generateParams, budget time.Duration, stop <-chan struct{}) *newPayloadResult {
	isAmsterdam := miner.chainConfig.IsAmsterdam(env.header.Number, env.header.Time)
	if delivered(stop) || env.gasPool.Available(isAmsterdam) < minTxGas(isAmsterdam) {
		return nil
	}
	interrupt := new(atomic.Int32)
	timer := time.AfterFunc(budget, func() {
		interrupt.Store(commitInterruptTimeout)
	})
	defer timer.Stop()

	before := env.tcount
	if err := miner.fillTransactions(ctx, interrupt, env); err != nil && !errors.Is(err, errBlockInterruptedByTimeout) {
		return &newPayloadResult{err: err}
	}
	// A read error sticks to the open state, even if the fill took nothing.
	if err := env.state.Error(); err != nil {
		return &newPayloadResult{err: fmt.Errorf("%w: %v", errStateReadFailure, err)}
	}
	if env.tcount == before || delivered(stop) {
		return nil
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
	return miner.finishWork(ctx, work, genParam)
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
		return open
	}
	accepted := payload.update(r, time.Since(start))
	span.SetAttributes(telemetry.BoolAttribute("update.accepted", accepted))
	if !accepted {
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
func (miner *Miner) runAppendIteration(ctx context.Context, start time.Time, budget time.Duration, payload *Payload, params *generateParams, open *environment) *environment {
	if open == nil {
		return nil
	}
	ctx, span, spanEnd := telemetry.StartSpan(ctx, "miner.appendIteration")
	var err error
	defer spanEnd(&err)

	r := miner.appendWork(ctx, open, params, budget, payload.stop)
	if r == nil {
		return open
	}
	if err = r.err; err != nil {
		// Drop open, which may hold transactions no sealed block has, or a
		// read error: add again after the next re-creation the payload takes.
		log.Info("Error while appending work", "id", payload.id, "err", err)
		open.discard()
		return nil
	}
	accepted := payload.update(r, time.Since(start))
	span.SetAttributes(telemetry.BoolAttribute("update.accepted", accepted))
	return open
}

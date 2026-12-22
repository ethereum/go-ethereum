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
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/miner/parallel"
	"github.com/ethereum/go-ethereum/params"
)

var (
	keptAppliedMeter = metrics.NewRegisteredMeter("miner/kept/applied", nil)
	keptStaleMeter   = metrics.NewRegisteredMeter("miner/kept/stale", nil)
	keptRefusedMeter = metrics.NewRegisteredMeter("miner/kept/refused", nil)
)

// keptSet holds the executions of the transactions a build ahead of the next
// payload included (Config.Prewarm), for the builds on the same parent. A
// build applies an execution instead of executing its transaction where the
// execution's reads still hold.
type keptSet struct {
	header   *types.Header  // the build's header, guessed ahead of the payload's
	coinbase common.Address // the build's fee recipient
	results  map[common.Hash]keptResult

	// The build's state database and its cached reader of the parent state,
	// for the builds applying the set (openState); nil if it kept none.
	db     state.Database
	reader state.Reader
}

// keptResult is an execution of a transaction, and the header values it read.
type keptResult struct {
	res   *speculative.Result
	reads parallel.HeaderReads
}

// keptStats counts what a build did with kept executions.
type keptStats struct {
	applied int // applied instead of executing the transaction
	stale   int // executed: a value the execution read differs
	refused int // executed: a header value the execution read differs (counted as the fill selects or plans the transaction)
}

func newKeptSet(header *types.Header, coinbase common.Address) *keptSet {
	return &keptSet{header: types.CopyHeader(header), coinbase: coinbase, results: make(map[common.Hash]keptResult)}
}

// openState opens the state of parent, the set's parent, reading through the
// set's cache, or returns nil if there is none. The caller checks usable first.
func (k *keptSet) openState(parent *types.Header) (*state.StateDB, error) {
	if k == nil || k.reader == nil {
		return nil, nil
	}
	return state.NewWithReader(parent.Root, k.db, k.reader)
}

// add keeps the execution of the transaction with the given hash.
func (k *keptSet) add(hash common.Hash, res *speculative.Result, reads parallel.HeaderReads) {
	k.results[hash] = keptResult{res: res, reads: reads}
}

// usable reports whether a build of header paying coinbase can apply the
// set's executions. It needs their parent (which fixes the number, the
// ancestors and the base fee), their rules, and their fork, which before
// Amsterdam also tells the blob parameter forks apart. It needs their blob
// base fee, which a blob parameter fork after Amsterdam can change while the
// rules and LatestFork stay the same. It needs their fee recipient, which is
// warm from a transaction's start (EIP-3651), so that an access to it costs
// less gas, also one that runs out of gas before it reads the account.
// HeaderReads tracks the other header values an execution can read. The cost
// per state byte (EIP-8037) is a constant.
func (k *keptSet) usable(config *params.ChainConfig, header *types.Header, coinbase common.Address) bool {
	return k.header.ParentHash == header.ParentHash &&
		k.coinbase == coinbase &&
		rules(config, k.header) == rules(config, header) &&
		config.LatestFork(k.header.Time) == config.LatestFork(header.Time) &&
		sameBig(blobBaseFee(config, k.header), blobBaseFee(config, header))
}

// blobBaseFee returns the blob base fee of the block of header, nil before
// Cancun.
func blobBaseFee(config *params.ChainConfig, header *types.Header) *big.Int {
	if header.ExcessBlobGas == nil {
		return nil
	}
	return eip4844.CalcBlobFee(config, header)
}

func sameBig(a, b *big.Int) bool {
	return (a == nil) == (b == nil) && (a == nil || a.Cmp(b) == 0)
}

func sameSlot(a, b *uint64) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// rules returns the rules the EVM executes the block of header with.
func rules(config *params.ChainConfig, header *types.Header) params.Rules {
	return config.Rules(header.Number, header.Difficulty.Sign() == 0, header.Time)
}

// get returns the kept execution of the transaction with the given hash, if
// each header value it read is the same in the header of env's build. The
// caller checks it against the block's state (Result.Stale). The set is shared
// by the builds on its parent: get changes only env.
func (k *keptSet) get(env *environment, hash common.Hash) *speculative.Result {
	kr, ok := k.results[hash]
	if !ok {
		return nil
	}
	h, b := k.header, env.header
	switch {
	case kr.reads&parallel.ReadTime != 0 && h.Time != b.Time,
		kr.reads&parallel.ReadRandom != 0 && (h.MixDigest != b.MixDigest || h.Difficulty.Cmp(b.Difficulty) != 0),
		kr.reads&parallel.ReadSlot != 0 && !sameSlot(h.SlotNumber, b.SlotNumber),
		kr.reads&parallel.ReadGasLimit != 0 && h.GasLimit != b.GasLimit:
		env.keptStats.refused++
		return nil
	}
	return kr.res
}

// applyKept includes tx with its kept execution, if the build has one it can
// apply (keptSet.get, applyKeptResult). It reports whether it did; if not, the
// block is unchanged.
func (env *environment) applyKept(tx *types.Transaction, rules fillRules) bool {
	if env.kept == nil {
		return false
	}
	r := env.kept.get(env, tx.Hash())
	return r != nil && env.applyKeptResult(tx, r, rules)
}

// applyKeptResult includes tx with r, its kept execution, if r's reads hold
// on the block's state. It reports whether it did; if not, the block is
// unchanged.
func (env *environment) applyKeptResult(tx *types.Transaction, r *speculative.Result, rules fillRules) bool {
	if r.Stale(env.state) {
		env.keptStats.stale++
		return false
	}
	if env.applyResult(tx, r, rules) != nil {
		return false
	}
	env.keptStats.applied++
	return true
}

// reportKept records what the fill of env did with kept executions.
func (env *environment) reportKept() {
	s := env.keptStats
	keptAppliedMeter.Mark(int64(s.applied))
	keptStaleMeter.Mark(int64(s.stale))
	keptRefusedMeter.Mark(int64(s.refused))
	log.Debug("Applied kept executions", "number", env.header.Number, "applied", s.applied, "stale", s.stale, "refused", s.refused)
}

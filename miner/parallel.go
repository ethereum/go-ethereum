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
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/txorder"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/miner/parallel"
	"github.com/ethereum/go-ethereum/params"
)

const (
	// parallelPlanFactor bounds a run of the engine to candidates for this
	// many times the gas left: some fail or don't fit.
	parallelPlanFactor = 4

	// parallelLargeShare makes a candidate needing this share of the gas left
	// end a run, unless it surely fits after the candidates before it.
	parallelLargeShare = 8
)

// parallelFill is what a build needs to fill its block with the parallel
// engine.
type parallelFill struct {
	workers int
	parent  *types.Header
	reader  state.Reader     // the parent state, through the block state's cache
	engine  *parallel.Engine // made by the build's first fill
}

// newParallelFill prepares a build on sdb, the parent state, to fill its block
// with the given number of workers. It returns the state the build fills,
// which reads the parent state through the cache the workers read it through:
// sdb's own if cached. A build that can't be filled in parallel gets sdb back,
// and no fill.
func newParallelFill(sdb *state.StateDB, parent *types.Header, workers int, cached bool) (*state.StateDB, *parallelFill, error) {
	// The partitioned tree's gas depends on accesses before the transaction.
	if sdb.Database().Type().Is(state.TypePBT) {
		return sdb, nil, nil
	}
	if cached {
		return sdb, &parallelFill{workers: workers, parent: parent, reader: sdb.Reader()}, nil
	}
	reader, _ := state.NewBlockExecutionReader(sdb.Reader(), nil, 0) // no prefetch to stop
	block, err := state.NewWithReader(parent.Root, sdb.Database(), reader)
	if err != nil {
		return nil, nil, err
	}
	return block, &parallelFill{workers: workers, parent: parent, reader: reader}, nil
}

// sharesSender reports whether a sender has transactions in both lists. The
// pools hold each sender in one of them, but can hand one over between the
// two calls that list them.
func sharesSender(plain, blob map[common.Address][]*txpool.LazyTransaction) bool {
	for addr := range blob {
		if _, ok := plain[addr]; ok {
			return true
		}
	}
	return false
}

// parallelEngine returns the engine filling the block of env, which has a
// parallel fill. The first call makes the engine, and a build whose engine
// can't be made fills sequentially: it gets nil.
func (miner *Miner) parallelEngine(ctx context.Context, env *environment) *parallel.Engine {
	fill := env.parallel
	if fill.engine == nil {
		engine, err := miner.newParallelEngine(ctx, env)
		if err != nil {
			log.Warn("Filling block sequentially", "number", env.header.Number, "err", err)
			env.parallel = nil
			return nil
		}
		fill.engine = engine
	}
	return fill.engine
}

func (miner *Miner) newParallelEngine(ctx context.Context, env *environment) (*parallel.Engine, error) {
	fill := env.parallel
	engine, err := parallel.New(parallel.Config{
		Workers:     fill.workers,
		ChainConfig: miner.chainConfig,
		Chain:       miner.chain,
		Header:      env.header,
		Coinbase:    env.coinbase,
		Root:        fill.parent.Root,
		Database:    env.state.Database(),
		Reader:      fill.reader,
		JumpDests:   miner.chain.JumpDestCache(),
		Precompiles: miner.chain.PrecompileCache(),
		TrackHeader: env.keep != nil,
		Shared:      env.keep != nil, // the payload's builds apply them too
		RecordAll:   env.keep != nil,
	})
	if err != nil {
		return nil, err
	}
	// The block state holds the system calls' writes: the workers need them.
	err = engine.Seed(func(sdb vm.StateDB) {
		evm := vm.NewEVM(core.NewEVMBlockContext(env.header, miner.chain, &env.coinbase), sdb, miner.chainConfig, vm.Config{})
		defer evm.Release()
		core.PreExecution(ctx, env.header.ParentBeaconRoot, fill.parent, miner.chainConfig, evm, env.header.Number, env.header.Time)
	})
	if err != nil {
		return nil, err
	}
	return engine, nil
}

// commitTransactionsParallel is commitTransactions on the parallel engine. It
// takes the candidates in runs, each executed ahead and committed in order,
// and makes the block a sequential fill makes, except for the order of
// transactions tied in tip and arrival, which master orders by the heap's
// layout too.
func (miner *Miner) commitTransactionsParallel(ctx context.Context, engine *parallel.Engine, env *environment, rules fillRules, plainTxs, blobTxs *txorder.TransactionsByPriceAndNonce, interrupt *atomic.Int32) error {
	block := &parallelBlock{ctx: ctx, miner: miner, env: env, rules: rules, interrupt: interrupt}
	for {
		if stop, err := env.fillStop(rules, interrupt); stop {
			return err
		}
		if !blobTxs.Empty() && env.blobs >= miner.maxBlobsPerBlock(env.header.Time) {
			blobTxs.Clear()
		}
		tasks, err := miner.planParallel(engine, env, rules, plainTxs, blobTxs, interrupt)
		if err != nil || len(tasks) == 0 {
			return err
		}
		if stopped, err := engine.Run(tasks, block); stopped || err != nil {
			return err
		}
	}
}

// planParallel takes the next run of candidates from plainTxs and blobTxs, in
// the order a sequential fill tries them if each gets included. It skips the
// senders whose next transaction can't fit in the block, as the sequential
// fill does: the gas and blob space left only shrink. A candidate that may fit
// only after some planned ones fail ends the run, and so does a large one.
// Planning stops at an interruption, as the sequential fill does.
func (miner *Miner) planParallel(engine *parallel.Engine, env *environment, rules fillRules, plainTxs, blobTxs *txorder.TransactionsByPriceAndNonce, interrupt *atomic.Int32) ([]*parallel.Task, error) {
	var (
		gasLeft   = env.gasPool.Available(rules.isAmsterdam)
		blobsLeft int
		gas       uint64
		blobs     int
		last      = make(map[common.Address]*parallel.Task)
		tasks     []*parallel.Task
	)
	if rules.isCancun {
		blobsLeft = miner.maxBlobsPerBlock(env.header.Time) - env.blobs
	}
	for gas/parallelPlanFactor < gasLeft { // gas < gasLeft*parallelPlanFactor, which can overflow
		if err := interrupted(interrupt); err != nil {
			return nil, err
		}
		txs, ltx, sender := nextTransaction(plainTxs, blobTxs)
		if ltx == nil {
			break
		}
		need := int(ltx.BlobGas / params.BlobTxBlobGasPerBlob)
		switch {
		case engine.Dropped(sender), ltx.Gas > gasLeft, rules.isCancun && need > blobsLeft:
			txs.Pop()
			continue
		case rules.isCancun && need > blobsLeft-blobs:
			return tasks, nil
		case len(tasks) > 0 && ltx.Gas >= gasLeft/parallelLargeShare && gas+ltx.Gas > gasLeft:
			return tasks, nil
		}
		gas += ltx.Gas
		blobs += need
		t := engine.NewTask(ltx, sender, last[sender])
		if env.kept != nil {
			if r := env.kept.get(env, ltx.Hash); r != nil {
				t.SetPreset(r)
			}
		}
		last[sender] = t
		tasks = append(tasks, t)
		txs.Shift()
	}
	return tasks, nil
}

// parallelBlock is the block of a build, as the parallel engine fills it.
type parallelBlock struct {
	ctx       context.Context
	miner     *Miner
	env       *environment
	rules     fillRules
	interrupt *atomic.Int32
	tx        *types.Transaction // resolved by Admit, included by Apply or Execute
}

// State implements parallel.Block.
func (b *parallelBlock) State() *state.StateDB {
	return b.env.state
}

// Admit implements parallel.Block with the sequential fill's checks. It
// resolves the transaction from the pool as the sequential fill does.
func (b *parallelBlock) Admit(t *parallel.Task) (parallel.Verdict, error) {
	if stop, err := b.env.fillStop(b.rules, b.interrupt); stop {
		return parallel.Stop, err
	}
	tx, verdict := b.miner.admit(b.env, b.rules, t.Lazy())
	switch verdict {
	case txSkip:
		return parallel.Skip, nil
	case txStop:
		return parallel.Stop, nil
	}
	b.tx = tx
	return parallel.Include, nil
}

// Apply implements parallel.Block. A build that keeps executions keeps r.
func (b *parallelBlock) Apply(t *parallel.Task, r *speculative.Result) error {
	if err := b.env.applyResult(b.tx, r, b.rules); err != nil {
		return err
	}
	if b.env.keep != nil {
		b.env.keep.add(b.tx.Hash(), r, t.HeaderReads())
	}
	if r == t.Preset() {
		b.env.keptStats.applied++
	}
	return nil
}

// applyResult includes tx with r, an execution whose reads hold on the block's
// state. It takes the gas from the block's gas pool as the transaction's state
// transition does, applies the execution's writes and gives the receipt the
// block's cumulative gas and the logs. If it returns an error, the block is
// unchanged.
func (env *environment) applyResult(tx *types.Transaction, r *speculative.Result, rules fillRules) error {
	if err := env.chargeGas(tx, r, rules); err != nil {
		return err
	}
	env.state.SetTxContext(tx.Hash(), env.tcount, uint32(env.tcount+1))
	accessList := r.Apply(env.state, env.coinbase, env.evm.GetRules())

	receipt := *r.Receipt
	receipt.CumulativeGasUsed = env.gasPool.CumulativeUsed()
	receipt.Logs = env.state.GetLogs(tx.Hash())
	env.header.GasUsed = env.gasPool.Used()
	env.include(tx, &receipt, accessList)
	return nil
}

// chargeGas takes the gas of the execution r of tx from the block's gas pool.
// If that fails, the pool is unchanged.
func (env *environment) chargeGas(tx *types.Transaction, r *speculative.Result, rules fillRules) error {
	var (
		gp   = env.gasPool
		snap = gp.Snapshot()
		used = r.Receipt.GasUsed
		err  error
	)
	if rules.isAmsterdam {
		if err = gp.CheckGasAmsterdam(min(tx.Gas(), params.MaxTxGas), tx.Gas()); err == nil {
			err = gp.ChargeGasAmsterdam(r.ExecutionGas, r.StateGas, used)
		}
	} else {
		if err = gp.CheckGasLegacy(tx.Gas()); err == nil {
			err = gp.ChargeGasLegacy(tx.Gas()-used, used)
		}
	}
	if err != nil {
		gp.Set(snap)
	}
	return err
}

// Execute implements parallel.Block with the sequential fill's execution. It
// applies the task's kept execution instead where it holds, as the sequential
// fill does: a payload build passes every task here once it fills sequentially.
// A kept execution the committer found stale is checked once more, which
// costs its reads, not an execution.
func (b *parallelBlock) Execute(t *parallel.Task) bool {
	env, tx := b.env, b.tx
	if r := t.Preset(); r != nil && env.applyKeptResult(tx, r, b.rules) {
		return true
	}
	env.state.SetTxContext(tx.Hash(), env.tcount, uint32(env.tcount+1))
	return env.keepSender(tx, b.miner.commitTransaction(b.ctx, env, tx))
}

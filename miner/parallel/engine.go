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

// Package parallel fills a block with transactions executed speculatively on
// several goroutines and committed in the block's order. The committer applies
// an execution whose reads still hold on the block's state, and falls back to
// sequential execution when needed.
package parallel

import (
	"errors"
	"maps"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/params"
)

var (
	appliedMeter    = metrics.NewRegisteredMeter("miner/parallel/applied", nil)
	staleMeter      = metrics.NewRegisteredMeter("miner/parallel/stale", nil)
	failedMeter     = metrics.NewRegisteredMeter("miner/parallel/failed", nil)
	recordedMeter   = metrics.NewRegisteredMeter("miner/parallel/recorded", nil)
	executionsMeter = metrics.NewRegisteredMeter("miner/parallel/executions", nil)
	waitTimer       = metrics.NewRegisteredResettingTimer("miner/parallel/wait", nil)
)

// seedPosition is where the writes of the block's system calls are, below
// every task.
const seedPosition = -1

// Config configures an Engine.
type Config struct {
	Workers     int // goroutines executing transactions
	ChainConfig *params.ChainConfig
	Chain       core.ChainContext
	Header      *types.Header  // the block being built
	Coinbase    common.Address // the block's fee recipient

	// The parent state: its root and database, and a reader of it, safe for
	// concurrent use, ideally caching what the block state reads too.
	Root     common.Hash
	Database state.Database
	Reader   state.Reader

	// Caches of the chain, shared with the block's EVM.
	JumpDests   vm.JumpDestCache
	Precompiles *vm.PrecompileCache

	// TrackHeader records which header values each execution reads
	// (Task.HeaderReads), at the cost of a hook on every opcode.
	TrackHeader bool

	// Shared marks each result as one that several blocks apply
	// (speculative.Result.Share), before the block applies it.
	Shared bool

	// RecordAll makes the committer record the executions it runs itself, as
	// the workers do, so that the block can keep them for later builds; where
	// recording fails, the block executes the transaction. After each result
	// it applies, the committer also publishes the balances changed
	// additively, for the executions after it to read.
	RecordAll bool
}

// Verdict is what the block decides about the next candidate.
type Verdict uint8

const (
	Include Verdict = iota // commit it
	Skip                   // leave it and its sender's later candidates out
	Stop                   // commit nothing more in this run
)

// Block is the block the committer fills.
type Block interface {
	// State returns the block's state.
	State() *state.StateDB

	// Admit decides about the candidate of t before it is committed. After
	// an Include, Apply or Execute runs on t before the next admission. An
	// error stops the run and is returned by it.
	Admit(t *Task) (Verdict, error)

	// Apply includes the transaction of t with r, an execution whose reads
	// hold on State. If it returns an error, the block is unchanged.
	Apply(t *Task, r *speculative.Result) error

	// Execute executes the transaction of t on State and includes it unless
	// it fails. It reports whether the sender's later candidates stay.
	Execute(t *Task) (keepSender bool)
}

// Stats counts what the engine did.
type Stats struct {
	Tasks      int           // candidates run
	Applied    int           // committed with their execution ahead
	Stale      int           // executions ahead found stale
	Failed     int           // executions ahead that failed or couldn't be applied
	Skipped    int           // candidates left out before their commit
	Executions int           // executions ahead
	Recorded   int           // transactions the committer executed itself and applied as results (Config.RecordAll)
	Wait       time.Duration // the committer's wait for executions
	Fallbacks  int           // runs that switched to sequential execution
}

// Engine fills one block in runs of candidates. It is not safe for concurrent
// use.
type Engine struct {
	cfg      Config
	store    *store
	signer   types.Signer
	blockCtx vm.BlockContext
	next     int                     // position of the next task
	dropped  map[common.Address]bool // senders left out
	stats    Stats

	published func(pos int) // test hook, run when a worker publishes a task's writes
}

// New returns an Engine filling the block of cfg.Header.
func New(cfg Config) (*Engine, error) {
	switch {
	case cfg.Workers < 1:
		return nil, errors.New("no workers")
	case cfg.ChainConfig == nil || cfg.Chain == nil || cfg.Header == nil:
		return nil, errors.New("no chain or header")
	case cfg.Database == nil || cfg.Reader == nil:
		return nil, errors.New("no parent state")
	}
	blockCtx := core.NewEVMBlockContext(cfg.Header, cfg.Chain, &cfg.Coinbase)
	return &Engine{
		cfg:      cfg,
		store:    newStore(),
		signer:   types.MakeSigner(cfg.ChainConfig, cfg.Header.Number, cfg.Header.Time),
		blockCtx: blockCtx,
		dropped:  make(map[common.Address]bool),
	}, nil
}

// Seed executes run, the block's system calls before its transactions, on the
// parent state, and makes its writes visible to every task.
func (e *Engine) Seed(run func(vm.StateDB)) error {
	reader := newVersionedReader(seedPosition, e.store, e.cfg.Reader)
	sdb, err := state.NewWithReader(e.cfg.Root, e.cfg.Database, reader)
	if err != nil {
		return err
	}
	rec := speculative.NewRecorder(sdb, reader, e.cfg.Coinbase)
	run(rec)
	if err := sdb.Error(); err != nil {
		return err
	}
	res, err := rec.Result()
	if err != nil {
		return err
	}
	// The tasks read balances, not the deltas applied to them.
	writes := maps.Clone(res.Writes())
	for addr := range res.Deltas() {
		writes[speculative.Key{Addr: addr, Field: speculative.Balance}] = speculative.BalanceValue(sdb.GetBalance(addr))
	}
	e.store.publish(seedPosition, writes, res.Codes())
	return nil
}

// NewTask returns the task of a candidate from sender, at the next position.
// The candidate must follow prev, the sender's previous one in the same run,
// if any.
func (e *Engine) NewTask(lazy *txpool.LazyTransaction, sender common.Address, prev *Task) *Task {
	t := &Task{pos: e.next, sender: sender, lazy: lazy}
	e.next++
	if prev != nil {
		prev.next = t
	}
	return t
}

// Dropped reports whether the candidates from sender are left out.
func (e *Engine) Dropped(sender common.Address) bool {
	return e.dropped[sender]
}

// Stats returns what the engine did so far.
func (e *Engine) Stats() Stats {
	return e.stats
}

// Run executes tasks, new ones in position order, and commits them to block in
// that order. It reports whether the block stopped the run, and returns the
// error of Admit that ended it.
func (e *Engine) Run(tasks []*Task, block Block) (stopped bool, err error) {
	var (
		start      = time.Now()
		before     = e.stats
		r          = newRun(e, tasks)
		i          int
		misses     int  // results the committer executed again, less those it applied
		sequential bool // the workers stopped, the committer executes the rest
	)
	r.start()
	defer func() {
		if !sequential {
			r.stop(i)
		}
		e.stats.Tasks += len(tasks)
		e.stats.Executions += r.executions
		e.stats.Wait += r.wait
		s := e.stats
		appliedMeter.Mark(int64(s.Applied - before.Applied))
		staleMeter.Mark(int64(s.Stale - before.Stale))
		failedMeter.Mark(int64(s.Failed - before.Failed))
		recordedMeter.Mark(int64(s.Recorded - before.Recorded))
		executionsMeter.Mark(int64(r.executions))
		waitTimer.Update(r.wait)
		log.Debug("Committed transactions executed ahead", "number", e.cfg.Header.Number, "tasks", len(tasks),
			"processed", i, "applied", s.Applied-before.Applied, "stale", s.Stale-before.Stale,
			"failed", s.Failed-before.Failed, "recorded", s.Recorded-before.Recorded, "skipped", s.Skipped-before.Skipped,
			"executions", r.executions, "wait", common.PrettyDuration(r.wait), "fallback", sequential,
			"elapsed", common.PrettyDuration(time.Since(start)), "stopped", stopped, "err", err)
	}()
	for ; i < len(tasks); i++ {
		t := tasks[i]
		if e.dropped[t.sender] {
			r.drop(t)
			e.stats.Skipped++
			continue
		}
		verdict, admitErr := block.Admit(t)
		if admitErr != nil {
			return false, admitErr
		}
		switch verdict {
		case Stop:
			return true, nil
		case Skip:
			e.dropped[t.sender] = true
			r.drop(t)
			e.stats.Skipped++
			continue
		}
		if sequential {
			if e.cfg.RecordAll && r.record(t, block) {
				e.stats.Recorded++
				continue
			}
			if !block.Execute(t) {
				e.dropped[t.sender] = true
			}
			continue
		}
		res := r.result(t)
		switch {
		case res == nil:
			e.stats.Failed++
		case res.Stale(block.State()):
			e.stats.Stale++
		default:
			if block.Apply(t, res) == nil {
				e.stats.Applied++
				if e.cfg.RecordAll {
					r.publishBalances(t.pos, res, block)
				}
				// An applied result takes back one miss, so the count grows
				// only while most results are executed again.
				misses = max(misses-1, 0)
				continue
			}
			e.stats.Failed++
		}
		r.withdraw(t)
		if e.cfg.RecordAll && r.record(t, block) {
			e.stats.Recorded++
		} else if !block.Execute(t) {
			e.dropped[t.sender] = true
			r.drop(t)
		}
		// Once the results executed again outnumber the applied ones by a
		// window, the candidates likely depend on each other in order, and
		// executing ahead costs more than it saves: fill the rest of the run
		// sequentially.
		if misses++; misses == r.window && i+1 < len(tasks) {
			r.stop(i + 1)
			sequential = true
			e.stats.Fallbacks++
		}
	}
	return false, nil
}

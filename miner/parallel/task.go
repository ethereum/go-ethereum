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

package parallel

import (
	"container/heap"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/speculative"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/vm"
)

// Task is a candidate transaction at its position in the block order.
type Task struct {
	pos    int
	sender common.Address
	lazy   *txpool.LazyTransaction
	next   *Task // the sender's next task, which waits for this one's execution

	preset *speculative.Result // an execution made before the run (SetPreset)

	// Guarded by the run's lock.
	state       taskState
	dropped     bool                // left out of the block: its execution is discarded
	result      *speculative.Result // a worker's result, its writes in the store; nil if none or withdrawn
	headerReads HeaderReads         // the header values the execution read, if tracked
	evm         *vm.EVM             // the EVM executing it
}

type taskState uint8

const (
	waiting  taskState = iota // for its sender's previous task
	ready                     // to be executed, or executing
	executed                  // or dropped
)

// Position returns the task's position in the block order.
func (t *Task) Position() int { return t.pos }

// Sender returns the sender of the task's transaction.
func (t *Task) Sender() common.Address { return t.sender }

// Lazy returns the task's transaction as the pool handed it out.
func (t *Task) Lazy() *txpool.LazyTransaction { return t.lazy }

// SetPreset gives the task an execution of its transaction made before the
// run. A worker takes it as the task's execution instead of executing the
// transaction, within the window as any task: the committer applies it if it
// holds, and executes the transaction if not. It must be called before the
// run.
func (t *Task) SetPreset(r *speculative.Result) { t.preset = r }

// Preset returns the execution SetPreset gave the task, nil if none.
func (t *Task) Preset() *speculative.Result { return t.preset }

// HeaderReads returns the header values the engine's execution of the task
// read, if it tracks them (Config.TrackHeader): none if the task's result is
// its preset. It is valid once the committer has the task's result, the one
// Block.Apply gets.
func (t *Task) HeaderReads() HeaderReads { return t.headerReads }

// taskHeap orders the ready tasks by position.
type taskHeap []*Task

func (h taskHeap) Len() int           { return len(h) }
func (h taskHeap) Less(i, j int) bool { return h[i].pos < h[j].pos }
func (h taskHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *taskHeap) Push(x any)        { *h = append(*h, x.(*Task)) }
func (h *taskHeap) Pop() any {
	old := *h
	t := old[len(old)-1]
	*h = old[:len(old)-1]
	return t
}

// lookahead is the window's size in tasks per worker, counting the task the
// committer waits for, and minWindow its least size. Further ahead, an
// execution is more likely to read a write that changes before its commit, or
// to be past the block's end. With few workers the window is larger than their
// share, so that they keep executing while the committer waits for a long
// execution.
const (
	lookahead = 16
	minWindow = 128
)

// windowSize returns the window's size in tasks for a number of workers.
func windowSize(workers int) int {
	return max(workers*lookahead, minWindow)
}

// run executes the tasks of one Run on the workers, the lowest ready position
// within the window first. A task waits for its sender's previous one.
type run struct {
	e       *Engine
	tasks   []*Task
	workers int // goroutines executing the tasks, at most one per task
	window  int // the window's size in tasks

	mu       sync.Mutex
	work     *sync.Cond // a task became ready, the window moved, or the run stopped
	finished *sync.Cond // a task got executed
	ready    taskHeap
	limit    int // position of the first task past the window
	stopped  bool
	wg       sync.WaitGroup

	executions int
	wait       time.Duration
}

func newRun(e *Engine, tasks []*Task) *run {
	workers := min(e.cfg.Workers, len(tasks))
	r := &run{e: e, tasks: tasks, workers: workers, window: windowSize(workers)}
	r.work = sync.NewCond(&r.mu)
	r.finished = sync.NewCond(&r.mu)
	waits := make(map[*Task]bool)
	for _, t := range tasks {
		if t.next != nil {
			waits[t.next] = true
		}
	}
	for _, t := range tasks {
		if !waits[t] {
			t.state = ready
			r.ready = append(r.ready, t)
		}
	}
	heap.Init(&r.ready)
	if len(tasks) > 0 {
		r.limit = tasks[0].pos + r.window
	}
	return r
}

// start starts the workers.
func (r *run) start() {
	r.wg.Add(r.workers)
	for range r.workers {
		go r.worker()
	}
}

func (r *run) worker() {
	defer r.wg.Done()
	for {
		t := r.take()
		if t == nil {
			return
		}
		if t.preset != nil {
			r.finish(t, t.preset, 0)
			continue
		}
		res, reads, _ := r.e.execute(t, r.running)
		r.finish(t, res, reads)
	}
}

// take returns the lowest ready task once it is within the committer's
// window, nil once the run stopped.
func (r *run) take() *Task {
	r.mu.Lock()
	defer r.mu.Unlock()

	for {
		for !r.stopped && (len(r.ready) == 0 || r.ready[0].pos >= r.limit) {
			r.work.Wait()
		}
		if r.stopped {
			return nil
		}
		t := heap.Pop(&r.ready).(*Task)
		if t.dropped {
			t.state = executed
			r.release(t.next)
			continue
		}
		if t.preset == nil {
			r.executions++
		}
		return t
	}
}

// running registers the EVM executing t, so that stop can cancel it.
func (r *run) running(t *Task, evm *vm.EVM) {
	r.mu.Lock()
	defer r.mu.Unlock()

	t.evm = evm
	if r.stopped || t.dropped {
		evm.Cancel()
	}
}

// finish records the execution of t and publishes its writes, unless t is
// out of the block, and readies the sender's next task.
func (r *run) finish(t *Task, res *speculative.Result, reads HeaderReads) {
	r.mu.Lock()
	defer r.mu.Unlock()

	t.state, t.evm = executed, nil
	if !t.dropped && !r.stopped {
		t.result, t.headerReads = res, reads
		if res != nil {
			r.e.store.publish(t.pos, res.Writes(), res.Codes())
			if r.e.published != nil {
				r.e.published(t.pos)
			}
		}
	}
	r.release(t.next)
	r.finished.Signal()
}

// release readies t, which waited for its sender's previous task.
func (r *run) release(t *Task) {
	if t != nil && t.state == waiting {
		t.state = ready
		heap.Push(&r.ready, t)
		r.work.Signal()
	}
}

// result moves the window to t, waits for the execution of t and returns its
// result, nil if it failed. Lowest-first scheduling has started t already, or
// the next worker that frees up takes it.
func (r *run) result(t *Task) *speculative.Result {
	r.mu.Lock()
	defer r.mu.Unlock()

	if limit := t.pos + r.window; limit > r.limit {
		// Moving by one position can make at most one more task eligible.
		if limit == r.limit+1 {
			r.work.Signal()
		} else {
			r.work.Broadcast()
		}
		r.limit = limit
	}
	if t.state != executed {
		started := time.Now()
		for t.state != executed {
			r.finished.Wait()
		}
		r.wait += time.Since(started)
	}
	return t.result
}

// record executes t on the committer, recording the execution as a worker
// does, and applies it if its reads hold on the block's state: they may not
// where the block executed an earlier task itself, without publishing its
// writes. It reports whether it applied the execution; if not, the block is
// unchanged.
func (r *run) record(t *Task, block Block) bool {
	res, reads, err := r.e.execute(t, nil)
	if err != nil || res.Stale(block.State()) {
		return false
	}
	r.mu.Lock()
	t.headerReads = reads
	r.mu.Unlock()
	if block.Apply(t, res) != nil {
		return false
	}
	r.e.store.publish(t.pos, res.Writes(), res.Codes())
	r.publishBalances(t.pos, res, block)
	return true
}

// publishBalances publishes the balances the commit of the task at pos
// changed additively, which the result's writes leave out: those it holds as
// deltas, and the fee recipient's.
func (r *run) publishBalances(pos int, res *speculative.Result, block Block) {
	var (
		sdb      = block.State()
		deltas   = res.Deltas()
		coinbase = r.e.cfg.Coinbase
		writes   = make(map[speculative.Key]speculative.Value, len(deltas)+2)
	)
	for addr := range deltas {
		writes[speculative.Key{Addr: addr, Field: speculative.Balance}] = speculative.BalanceValue(sdb.GetBalance(addr))
	}
	writes[speculative.Key{Addr: coinbase, Field: speculative.Exists}] = speculative.BoolValue(sdb.Exist(coinbase))
	writes[speculative.Key{Addr: coinbase, Field: speculative.Balance}] = speculative.BalanceValue(sdb.GetBalance(coinbase))
	r.e.store.publish(pos, writes, nil)
}

// withdraw withdraws the task's speculative writes.
func (r *run) withdraw(t *Task) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.unpublish(t)
}

func (r *run) unpublish(t *Task) {
	if t.result != nil {
		r.e.store.unpublish(t.pos, t.result.Writes())
		t.result = nil
	}
}

// drop leaves t and its sender's later tasks out of the block: their
// executions are withdrawn, cancelled, or discarded when they finish. The
// tasks after a dropped one are dropped already.
func (r *run) drop(t *Task) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for ; t != nil && !t.dropped; t = t.next {
		t.dropped = true
		if t.evm != nil {
			t.evm.Cancel()
		}
		r.unpublish(t)
	}
}

// stop ends the run: it cancels the executions in progress, waits for the
// workers and withdraws the writes of the tasks not committed.
func (r *run) stop(committed int) {
	r.mu.Lock()
	r.stopped = true
	for _, t := range r.tasks {
		if t.evm != nil {
			t.evm.Cancel()
		}
	}
	r.work.Broadcast()
	r.mu.Unlock()

	r.wg.Wait()
	for _, t := range r.tasks[committed:] {
		r.unpublish(t)
	}
}

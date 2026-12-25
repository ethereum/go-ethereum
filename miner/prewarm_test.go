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
	"math"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/mclock"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// setPrewarmMaxAge sets the prewarm's maximum head age for a test.
func setPrewarmMaxAge(t *testing.T, maxAge time.Duration) {
	old := prewarmMaxAge
	prewarmMaxAge = maxAge
	t.Cleanup(func() { prewarmMaxAge = old })
}

// newPrewarmMiner returns a miner building with engine, with Config.Prewarm on
// a simulated clock and the pool's test transactions pending. It is closed
// after the test, before its pool and chain.
func newPrewarmMiner(t *testing.T, engine consensus.Engine) (*Miner, *testWorkerBackend, *mclock.Simulated) {
	b := newTestWorkerBackend(t, params.TestChainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase(), 0)
	t.Cleanup(b.chain.Stop)
	t.Cleanup(func() { b.txPool.Close() })
	b.txPool.Add(pendingTxs, true)
	config := testConfig
	config.Prewarm = true
	miner := New(b, config, engine)
	clock := new(mclock.Simulated)
	miner.clock = clock // the loop reads it on the first head
	t.Cleanup(miner.Close)
	return miner, b, clock
}

func newHeads(b *testWorkerBackend, n int) []*types.Block {
	_, blocks, _ := core.GenerateChainWithGenesis(b.genesis, ethash.NewFaker(), n, nil)
	return blocks
}

func insertHeads(t *testing.T, b *testWorkerBackend, blocks ...*types.Block) {
	t.Helper()
	for _, block := range blocks {
		if _, err := b.chain.InsertChain(types.Blocks{block}); err != nil {
			t.Fatalf("failed to insert block %d: %v", block.NumberU64(), err)
		}
	}
}

// TestPrewarm checks that a new head gets its pending block built once the
// delay has passed, with the pool's transactions, that Close cancels a build
// not started yet, and that without Config.Prewarm the miner starts no prewarm.
func TestPrewarm(t *testing.T) {
	setPrewarmMaxAge(t, math.MaxInt64) // the test chain's blocks date from 1970
	miner, b, clock := newPrewarmMiner(t, ethash.NewFaker())

	// New, empty heads: the pool's transaction stays pending.
	heads := newHeads(b, 2)
	head := heads[0]
	insertHeads(t, b, head)
	clock.WaitForTimers(1)
	clock.Run(prewarmDelay - 1)
	if miner.pending.resolve(head.Hash()) != nil {
		t.Fatal("pending block built before the delay")
	}
	clock.Run(1)
	built := miner.pending.resolve(head.Hash())
	if built == nil {
		t.Fatal("no pending block built on the new head")
	}
	if built.block.ParentHash() != head.Hash() {
		t.Fatalf("pending block on %x, want %x", built.block.ParentHash(), head.Hash())
	}
	txs := built.block.Transactions()
	if len(txs) != len(pendingTxs) || txs[0].Hash() != pendingTxs[0].Hash() {
		t.Fatalf("pending block has %d transactions, want the pool's %d", len(txs), len(pendingTxs))
	}

	insertHeads(t, b, heads[1])
	clock.WaitForTimers(1)
	closed := make(chan struct{})
	go func() {
		miner.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for a build that hasn't started")
	}
	clock.Run(prewarmDelay)
	if miner.pending.resolve(heads[1].Hash()) != nil {
		t.Fatal("pending block built after Close")
	}

	if New(b, testConfig, ethash.NewFaker()).prewarmDone != nil {
		t.Fatal("prewarm started without Config.Prewarm")
	}
}

// TestPrewarmStaleHead checks that a head older than prewarmMaxAge, one the
// node is catching up on, gets no pending block.
func TestPrewarmStaleHead(t *testing.T) {
	miner, b, clock := newPrewarmMiner(t, ethash.NewFaker())

	head := newHeads(b, 1)[0] // from 1970
	insertHeads(t, b, head)
	clock.WaitForTimers(1)
	clock.Run(prewarmDelay)
	if miner.pending.resolve(head.Hash()) != nil {
		t.Fatal("pending block built on a head older than prewarmMaxAge")
	}
}

// TestPrewarmSkipsPayloadHead checks that a head a payload builds on within the
// prewarm's delay gets no pending block: the payload's build loads the same state.
func TestPrewarmSkipsPayloadHead(t *testing.T) {
	setPrewarmMaxAge(t, math.MaxInt64)
	miner, b, clock := newPrewarmMiner(t, ethash.NewFaker())
	miner.config.Recommit = time.Duration(math.MaxInt64) // the payload builds once

	head := newHeads(b, 1)[0]
	insertHeads(t, b, head)
	payload, err := miner.buildPayload(context.Background(), &BuildPayloadArgs{
		Parent:       head.Hash(),
		Timestamp:    head.Time() + 12,
		FeeRecipient: common.HexToAddress("0xdeadbeef"),
	}, false)
	if err != nil {
		t.Fatalf("failed to build the payload: %v", err)
	}
	t.Cleanup(func() { payload.ResolveFull() }) // its build is done before the chain stops

	clock.WaitForTimers(1)
	clock.Run(prewarmDelay)
	if miner.pending.resolve(head.Hash()) != nil {
		t.Fatal("pending block built on a head a payload builds on")
	}
}

// TestPrewarmLatestHead checks that heads arriving before a build is done are
// not built on one by one, and that the next build is on the latest of them,
// not before its delay.
func TestPrewarmLatestHead(t *testing.T) {
	setPrewarmMaxAge(t, math.MaxInt64)
	miner, b, clock := newPrewarmMiner(t, ethash.NewFaker())

	heads := newHeads(b, 5)
	latest := heads[len(heads)-1].Hash()
	insertHeads(t, b, heads[0])
	clock.WaitForTimers(1)
	clock.Run(prewarmDelay - 1)
	insertHeads(t, b, heads[1:]...)
	clock.Run(1) // the build on the first head finds it superseded
	if miner.pending.resolve(latest) != nil {
		t.Fatal("pending block built on the latest head before its delay")
	}
	clock.WaitForTimers(1)
	if n := clock.ActiveTimers(); n != 1 {
		t.Fatalf("%d builds scheduled, want 1", n)
	}
	clock.Run(prewarmDelay)
	if miner.pending.resolve(latest) == nil {
		t.Fatal("no pending block built on the latest head")
	}
}

// blockingEngine holds the miner's builds in Prepare until release is closed.
type blockingEngine struct {
	consensus.Engine
	started chan struct{}
	release chan struct{}
}

func (e *blockingEngine) Prepare(chain consensus.ChainHeaderReader, header *types.Header) error {
	e.started <- struct{}{}
	<-e.release
	return e.Engine.Prepare(chain, header)
}

// TestPrewarmClose checks that Close waits for a build in progress, that the
// chain doesn't wait on the closing loop meanwhile, even with more heads than
// the loop's channel holds, and that a second Close returns at once.
func TestPrewarmClose(t *testing.T) {
	setPrewarmMaxAge(t, math.MaxInt64)
	engine := &blockingEngine{Engine: ethash.NewFaker(), started: make(chan struct{}, 1), release: make(chan struct{})}
	miner, b, clock := newPrewarmMiner(t, engine)
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(engine.release) }) }) // before the miner's Close

	heads := newHeads(b, 1+2*chainHeadChanSize)
	insertHeads(t, b, heads[0])
	clock.WaitForTimers(1)
	go clock.Run(prewarmDelay)
	select {
	case <-engine.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the build didn't start")
	}
	closed := make(chan struct{})
	go func() {
		miner.Close()
		close(closed)
	}()
	<-miner.prewarmQuit

	inserted := make(chan error, 1)
	go func() {
		for _, block := range heads[1:] {
			if _, err := b.chain.InsertChain(types.Blocks{block}); err != nil {
				inserted <- err
				return
			}
		}
		inserted <- nil
	}()
	select {
	case err := <-inserted:
		if err != nil {
			t.Fatalf("failed to insert the heads: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("block insertion waits on the closing prewarm loop")
	}
	select {
	case <-closed:
		t.Fatal("Close returned with a build in progress")
	default:
	}
	release.Do(func() { close(engine.release) })
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close didn't return after the build")
	}
	miner.Close()
}

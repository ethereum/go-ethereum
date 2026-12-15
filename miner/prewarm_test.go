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

// prebuilt returns the executions the prewarm kept from its build on head, nil
// if it hasn't built on head.
func prebuilt(miner *Miner, head common.Hash) *keptSet {
	if kept := miner.kept.Load(); kept != nil && kept.header.ParentHash == head {
		return kept
	}
	return nil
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

// TestPrewarm checks that a new head gets its next block built once the delay
// has passed, with the executions of the pool's transactions kept, that Close
// cancels a build not started yet, and that without Config.Prewarm the miner
// starts no prewarm.
func TestPrewarm(t *testing.T) {
	setPrewarmMaxAge(t, math.MaxInt64) // the test chain's blocks date from 1970
	miner, b, clock := newPrewarmMiner(t, ethash.NewFaker())

	// New, empty heads: the pool's transaction stays pending.
	heads := newHeads(b, 2)
	head := heads[0]
	insertHeads(t, b, head)
	clock.WaitForTimers(1)
	clock.Run(prewarmDelay - 1)
	if prebuilt(miner, head.Hash()) != nil {
		t.Fatal("next block built before the delay")
	}
	clock.Run(1)
	kept := prebuilt(miner, head.Hash())
	if kept == nil {
		t.Fatal("no next block built on the new head")
	}
	if kept.header.Time != head.Time()+defaultPayloadGap || kept.coinbase != testConfig.PendingFeeRecipient {
		t.Fatalf("next block at %d for %x, want %d for %x", kept.header.Time, kept.coinbase, head.Time()+defaultPayloadGap, testConfig.PendingFeeRecipient)
	}
	if _, ok := kept.results[pendingTxs[0].Hash()]; len(kept.results) != len(pendingTxs) || !ok {
		t.Fatalf("%d executions kept, want the pool's %d", len(kept.results), len(pendingTxs))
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
	if prebuilt(miner, heads[1].Hash()) != nil {
		t.Fatal("next block built after Close")
	}

	if New(b, testConfig, ethash.NewFaker()).prewarmDone != nil {
		t.Fatal("prewarm started without Config.Prewarm")
	}
}

// TestPrewarmStaleHead checks that a head older than prewarmMaxAge, one the
// node is catching up on, gets no next block.
func TestPrewarmStaleHead(t *testing.T) {
	miner, b, clock := newPrewarmMiner(t, ethash.NewFaker())

	head := newHeads(b, 1)[0] // from 1970
	insertHeads(t, b, head)
	clock.WaitForTimers(1)
	clock.Run(prewarmDelay)
	if prebuilt(miner, head.Hash()) != nil {
		t.Fatal("next block built on a head older than prewarmMaxAge")
	}
}

// TestPrewarmSkipsPayloadHead checks that a head a payload builds on within the
// prewarm's delay gets no next block: the payload's build loads the same state.
// The executions kept on the head's parent are dropped all the same.
func TestPrewarmSkipsPayloadHead(t *testing.T) {
	setPrewarmMaxAge(t, math.MaxInt64)
	miner, b, clock := newPrewarmMiner(t, ethash.NewFaker())
	miner.config.Recommit = time.Duration(math.MaxInt64) // the payload builds once

	head := newHeads(b, 1)[0]
	miner.kept.Store(newKeptSet(&types.Header{ParentHash: head.ParentHash()}, common.Address{}))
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
	if prebuilt(miner, head.Hash()) != nil {
		t.Fatal("next block built on a head a payload builds on")
	}
	if miner.kept.Load() != nil {
		t.Fatal("executions kept on the head's parent not dropped")
	}
}

// TestPrewarmLatestHead checks that heads arriving before a build is done are
// not built on one by one, that the next build is on the latest of them, not
// before its delay, and that a build due on an earlier head keeps its set.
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
	if prebuilt(miner, latest) != nil {
		t.Fatal("next block built on the latest head before its delay")
	}
	clock.WaitForTimers(1)
	if n := clock.ActiveTimers(); n != 1 {
		t.Fatalf("%d builds scheduled, want 1", n)
	}
	clock.Run(prewarmDelay)
	if prebuilt(miner, latest) == nil {
		t.Fatal("no next block built on the latest head")
	}
	// A build due on a head that is no longer the current one, as after a
	// reorg back to the latest, leaves the executions kept on the latest.
	miner.prewarm(heads[0].Header())
	if prebuilt(miner, latest) == nil {
		t.Fatal("executions kept on the current head dropped by a build due on an earlier one")
	}
}

// TestPrewarmNextPayload checks that the build ahead guesses the next payload's
// time from the shortest gap from a parent to its payload seen so far, and its
// fee recipient from the latest payload, and that a payload request the miner
// rejects changes neither.
func TestPrewarmNextPayload(t *testing.T) {
	miner, b, _ := newPrewarmMiner(t, ethash.NewFaker())
	miner.config.Recommit = time.Duration(math.MaxInt64) // the payload builds once

	head := newHeads(b, 1)[0]
	insertHeads(t, b, head)
	check := func(after string, want nextPayload) {
		t.Helper()
		if have := miner.nextPayload(); have != want {
			t.Errorf("after %s: guess %+v, want %+v", after, have, want)
		}
	}
	check("no payload", nextPayload{defaultPayloadGap, testConfig.PendingFeeRecipient})
	payload, err := miner.buildPayload(context.Background(), &BuildPayloadArgs{
		Parent:       head.Hash(),
		Timestamp:    head.Time() + 24,
		FeeRecipient: common.Address{1},
	}, false)
	if err != nil {
		t.Fatalf("failed to build the payload: %v", err)
	}
	t.Cleanup(func() { payload.ResolveFull() }) // its build is done before the chain stops
	check("a payload", nextPayload{24, common.Address{1}})

	if _, err := miner.buildPayload(context.Background(), &BuildPayloadArgs{
		Parent:       head.Hash(),
		Timestamp:    head.Time() + 6,
		FeeRecipient: common.Address{2},
		Withdrawals:  types.Withdrawals{}, // before Shanghai
	}, false); err == nil {
		t.Fatal("payload with withdrawals before Shanghai built")
	}
	check("a rejected request", nextPayload{24, common.Address{1}})

	miner.notePayload(&BuildPayloadArgs{Parent: head.Hash(), Timestamp: head.Time() + 12, FeeRecipient: common.Address{3}})
	check("a shorter gap", nextPayload{12, common.Address{3}})
	miner.notePayload(&BuildPayloadArgs{Parent: head.Hash(), Timestamp: head.Time() + 36, FeeRecipient: common.Address{4}})
	check("a longer gap", nextPayload{12, common.Address{4}})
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

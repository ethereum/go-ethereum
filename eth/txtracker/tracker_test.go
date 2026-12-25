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

package txtracker

import (
	"maps"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

// mockChain implements the Chain interface for testing.
//
// Blocks are stored by hash to exercise the reorg-safe lookup path in
// tracker.handleChainHead (which calls GetBlock(hash, number)). A separate
// canonicalByNum index maps each height to its canonical block hash, used
// by GetCanonicalHash in the finalization-credit path.
type mockChain struct {
	mu             sync.Mutex
	headFeed       event.Feed
	blocksByHash   map[common.Hash]*types.Block
	canonicalByNum map[uint64]common.Hash
	finalNum       uint64
}

func newMockChain() *mockChain {
	return &mockChain{
		blocksByHash:   make(map[common.Hash]*types.Block),
		canonicalByNum: make(map[uint64]common.Hash),
	}
}

func (c *mockChain) SubscribeChainHeadEvent(ch chan<- core.ChainHeadEvent) event.Subscription {
	return c.headFeed.Subscribe(ch)
}

func (c *mockChain) GetBlock(hash common.Hash, number uint64) *types.Block {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blocksByHash[hash]
}

func (c *mockChain) GetCanonicalHash(number uint64) common.Hash {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canonicalByNum[number]
}

func (c *mockChain) CurrentFinalBlock() *types.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finalNum == 0 {
		return nil
	}
	return &types.Header{Number: new(big.Int).SetUint64(c.finalNum)}
}

// addBlock adds a canonical block at the given height. Overwrites any
// prior canonical block at that height.
func (c *mockChain) addBlock(num uint64, txs []*types.Transaction) *types.Block {
	return c.addBlockAtHeight(num, num, txs, true)
}

// addBlockAtHeight adds a block at the given height. The salt parameter
// ensures distinct block hashes for two blocks at the same height (used
// for reorg tests). If canonical is true, the block becomes the canonical
// block for that height (looked up by GetCanonicalHash).
func (c *mockChain) addBlockAtHeight(num, salt uint64, txs []*types.Transaction, canonical bool) *types.Block {
	return c.addBlockAtHeightWithTime(num, salt, txs, canonical, uint64(time.Now().Unix()+3600))
}

// addBlockAtHeightWithTime is like addBlockAtHeight but takes an explicit
// block time. Used by the pre-slot gate test, which needs a block whose
// slot start is BEFORE the moment NotifyAccepted recorded its tx.
func (c *mockChain) addBlockAtHeightWithTime(num, salt uint64, txs []*types.Transaction, canonical bool, blockTime uint64) *types.Block {
	c.mu.Lock()
	defer c.mu.Unlock()
	header := &types.Header{
		Number: new(big.Int).SetUint64(num),
		Extra:  big.NewInt(int64(salt)).Bytes(),
		Time:   blockTime,
	}
	block := types.NewBlock(header, &types.Body{Transactions: txs}, nil, trie.NewListHasher())
	c.blocksByHash[block.Hash()] = block
	if canonical {
		c.canonicalByNum[num] = block.Hash()
	}
	return block
}

func (c *mockChain) setFinalBlock(num uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finalNum = num
}

// sendHead emits a chain head event for the canonical block at the given
// height. The emitted header carries the real block's hash so the
// tracker's GetBlock(hash, number) lookup resolves correctly.
func (c *mockChain) sendHead(num uint64) {
	c.mu.Lock()
	hash := c.canonicalByNum[num]
	block := c.blocksByHash[hash]
	c.mu.Unlock()
	if block == nil {
		panic("sendHead: no canonical block at height")
	}
	c.headFeed.Send(core.ChainHeadEvent{Header: block.Header()})
}

// sendHeadBlock emits a chain head event for the given block (may be
// non-canonical). Used for reorg tests.
func (c *mockChain) sendHeadBlock(block *types.Block) {
	c.headFeed.Send(core.ChainHeadEvent{Header: block.Header()})
}

func makeTx(nonce uint64) *types.Transaction {
	return types.NewTx(&types.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(1), Gas: 21000})
}

// mockConsumer records the counts the tracker reports.
type mockConsumer struct {
	mu      sync.Mutex
	signals []signal
}

type signal struct {
	inclusions, finalized map[string]int
}

func (c *mockConsumer) NotifyBlock(inclusions, finalized map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.signals = append(c.signals, signal{inclusions, finalized})
}

// last returns the most recent signal, and fails the test if there is none.
func (c *mockConsumer) last(t *testing.T) signal {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.signals) == 0 {
		t.Fatal("tracker emitted no signal")
	}
	return c.signals[len(c.signals)-1]
}

// waitStep blocks until the tracker has processed one event.
func waitStep(t *testing.T, tr *Tracker) {
	t.Helper()
	select {
	case <-tr.step:
	case <-time.After(time.Second):
		t.Fatal("timeout waiting for tracker step")
	}
}

// TestNotifyAcceptedFirstDelivererWins verifies duplicate accepts
// preserve the original deliverer.
func TestNotifyAcceptedFirstDelivererWins(t *testing.T) {
	tr := New()
	tx := makeTx(1)
	tr.NotifyAccepted("peerA", []common.Hash{tx.Hash()})
	tr.NotifyAccepted("peerB", []common.Hash{tx.Hash()})

	tr.mu.Lock()
	defer tr.mu.Unlock()
	ti, ok := tr.txs.Peek(tx.Hash())
	if !ok {
		t.Fatal("tx not tracked")
	}
	if ti.Deliverer != "peerA" {
		t.Fatalf("expected first deliverer peerA to win, got %q", ti.Deliverer)
	}
	if tr.txs.Len() != 1 {
		t.Fatalf("expected single tracked tx, got %d", tr.txs.Len())
	}
}

// TestHandleChainHeadEmitsInclusions verifies the tracker emits a
// correct per-peer inclusion map to its consumer when a head block
// contains tracked transactions.
func TestHandleChainHeadEmitsInclusions(t *testing.T) {
	tr := New()
	chain := newMockChain()
	consumer := &mockConsumer{}
	tr.Start(chain, consumer)
	defer tr.Stop()

	tx1, tx2 := makeTx(1), makeTx(2)
	tr.NotifyAccepted("peerA", []common.Hash{tx1.Hash()})
	tr.NotifyAccepted("peerB", []common.Hash{tx2.Hash()})

	chain.addBlock(1, []*types.Transaction{tx1, tx2})
	chain.sendHead(1)
	waitStep(t, tr)

	sig := consumer.last(t)
	if sig.inclusions["peerA"] != 1 {
		t.Errorf("peerA inclusions: got %d, want 1", sig.inclusions["peerA"])
	}
	if sig.inclusions["peerB"] != 1 {
		t.Errorf("peerB inclusions: got %d, want 1", sig.inclusions["peerB"])
	}
	if len(sig.finalized) != 0 {
		t.Errorf("expected empty finalized map, got %v", sig.finalized)
	}
}

// TestFrameTxPayloadHash verifies that frame transactions are matched by the
// payload hash the fetcher reports, not by the transaction hash that variants
// with other proofs share.
func TestFrameTxPayloadHash(t *testing.T) {
	tr := New()
	chain := newMockChain()
	consumer := &mockConsumer{}
	tr.Start(chain, consumer)
	defer tr.Stop()

	var variants [2]*types.Transaction
	for i := range variants {
		proof := make([]byte, 65)
		proof[0] = byte(i)
		variants[i] = types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(1),
			Frames: []types.Frame{{
				Mode: types.ModeProof, Target: &params.Secp256k1VerifierAddress, Value: new(uint256.Int),
				Data: append(types.Secp256k1Claim(common.Address{1}, common.Hash{}), proof...),
			}},
			Fees: types.Fees{MaxFee: new(uint256.Int), MaxPriorityFeePerGas: new(uint256.Int)},
		})
	}
	if variants[0].Hash() != variants[1].Hash() {
		t.Fatal("variants have different transaction hashes")
	}
	tr.NotifyAccepted("peerA", []common.Hash{variants[0].PayloadHash()})
	tr.NotifyAccepted("peerB", []common.Hash{variants[1].PayloadHash()})

	chain.addBlock(1, variants[:1])
	chain.setFinalBlock(1)
	chain.sendHead(1)
	waitStep(t, tr)

	want := map[string]int{"peerA": 1}
	if sig := consumer.last(t); !maps.Equal(sig.inclusions, want) || !maps.Equal(sig.finalized, want) {
		t.Fatalf("got inclusions %v and finalizations %v, want %v", sig.inclusions, sig.finalized, want)
	}
}

// TestHandleChainHeadEmitsFinalization verifies that when finalization
// advances, the consumer receives per-peer finalization credits
// accumulated over the newly-finalized range, exactly once.
func TestHandleChainHeadEmitsFinalization(t *testing.T) {
	tr := New()
	chain := newMockChain()
	consumer := &mockConsumer{}
	tr.Start(chain, consumer)
	defer tr.Stop()

	tx := makeTx(1)
	tr.NotifyAccepted("peerA", []common.Hash{tx.Hash()})

	// Include in block 1, not yet finalized.
	chain.addBlock(1, []*types.Transaction{tx})
	chain.sendHead(1)
	waitStep(t, tr)

	if credits := consumer.last(t).finalized["peerA"]; credits != 0 {
		t.Fatalf("expected no finalization credits before finalization, got %d", credits)
	}

	// Finalize block 1; next head triggers the finalization scan.
	chain.setFinalBlock(1)
	chain.addBlock(2, nil)
	chain.sendHead(2)
	waitStep(t, tr)

	if credits := consumer.last(t).finalized["peerA"]; credits != 1 {
		t.Fatalf("expected 1 finalization credit, got %d", credits)
	}

	// The next head must not re-credit the already-finalized range.
	chain.addBlock(3, nil)
	chain.sendHead(3)
	waitStep(t, tr)

	if credits := consumer.last(t).finalized["peerA"]; credits != 0 {
		t.Fatalf("finalization credit re-emitted on a later head: got %d", credits)
	}
}

// TestFinalizationSkipsOrphanedInclusion verifies the finalization scan
// re-checks the recorded inclusion block hash against the canonical chain:
// a tx whose recorded inclusion block was reorged out must not yield a
// finalization credit.
func TestFinalizationSkipsOrphanedInclusion(t *testing.T) {
	tr := New()
	chain := newMockChain()
	consumer := &mockConsumer{}
	tr.Start(chain, consumer)
	defer tr.Stop()

	tx := makeTx(1)
	tr.NotifyAccepted("peerA", []common.Hash{tx.Hash()})

	// The tx is first seen in block A at height 1 (canonical at the time),
	// recording (BlockNum=1, BlockHash=A).
	blockA := chain.addBlockAtHeight(1, 1, []*types.Transaction{tx}, true)
	chain.sendHeadBlock(blockA)
	waitStep(t, tr)

	// Reorg: sibling B (without the tx) becomes canonical at height 1.
	chain.addBlockAtHeight(1, 2, nil, true)

	// Finalize height 1; next head triggers the finalization scan. The
	// recorded hash A no longer matches canonical-at-1 (now B), so no
	// credit may be emitted.
	chain.setFinalBlock(1)
	chain.addBlock(2, nil)
	chain.sendHead(2)
	waitStep(t, tr)

	if credits := consumer.last(t).finalized["peerA"]; credits != 0 {
		t.Fatalf("expected no credit for orphaned inclusion, got %d", credits)
	}
}

// TestReorgSafety verifies the tracker resolves the head block by HASH
// so a head event pointing at a sibling block does not emit inclusions
// from the canonical block at the same height.
func TestReorgSafety(t *testing.T) {
	tr := New()
	chain := newMockChain()
	consumer := &mockConsumer{}
	tr.Start(chain, consumer)
	defer tr.Stop()

	tx := makeTx(1)
	tr.NotifyAccepted("peerA", []common.Hash{tx.Hash()})

	// Two blocks at height 1: canonical A contains tx; sibling B does not.
	blockA := chain.addBlockAtHeight(1, 1, []*types.Transaction{tx}, true)
	blockB := chain.addBlockAtHeight(1, 2, nil, false)
	if blockA.Hash() == blockB.Hash() {
		t.Fatal("sibling blocks ended up with the same hash")
	}

	// Head announces sibling B — emit must contain no peerA inclusions.
	chain.sendHeadBlock(blockB)
	waitStep(t, tr)
	if incl := consumer.last(t).inclusions["peerA"]; incl != 0 {
		t.Fatalf("sibling-B head should emit 0 peerA inclusions, got %d", incl)
	}

	// Head announces canonical A — emit must contain 1 peerA inclusion.
	chain.sendHeadBlock(blockA)
	waitStep(t, tr)
	if incl := consumer.last(t).inclusions["peerA"]; incl != 1 {
		t.Fatalf("canonical-A head should emit 1 peerA inclusion, got %d", incl)
	}
}

// TestPreSlotGate verifies that a tx delivered at or after the slot of its
// inclusion block is not reported in the inclusion signal. This blocks the
// simple post-block-propagation re-broadcast attribution attack: a peer that
// learns a tx from the just-mined block and re-broadcasts it to our pool
// should not gain credit when that block is processed. The finalization
// path applies the same gate (ti.AddedAt >= blockTime) because entries
// skipped here never record a BlockNum/BlockHash.
func TestPreSlotGate(t *testing.T) {
	tr := New()
	chain := newMockChain()
	consumer := &mockConsumer{}
	tr.Start(chain, consumer)
	defer tr.Stop()

	// Pin the tracker's clock so NotifyAccepted records a known addedAt.
	const delivery = uint64(1_000_000)
	tr.now = func() uint64 { return delivery }

	// peerA delivers two txs at the same instant.
	preTx := makeTx(1)
	postTx := makeTx(2)
	tr.NotifyAccepted("peerA", []common.Hash{preTx.Hash(), postTx.Hash()})

	// Block 1: slot strictly AFTER delivery — pre-slot, credit allowed.
	chain.addBlockAtHeightWithTime(1, 1, []*types.Transaction{preTx}, true, delivery+100)
	chain.sendHead(1)
	waitStep(t, tr)

	if incl := consumer.last(t).inclusions["peerA"]; incl != 1 {
		t.Fatalf("expected 1 inclusion for pre-slot delivery, got %d", incl)
	}

	// Block 2: slot strictly BEFORE delivery — post-slot, must NOT credit.
	chain.addBlockAtHeightWithTime(2, 2, []*types.Transaction{postTx}, true, delivery-1)
	chain.sendHead(2)
	waitStep(t, tr)

	if incl := consumer.last(t).inclusions["peerA"]; incl != 0 {
		t.Fatalf("expected 0 inclusions for post-slot delivery, got %d", incl)
	}
}

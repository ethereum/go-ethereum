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

package catalyst

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
)

const (
	deepReorgHead = 300 // Height of the canonical chain the node starts on
	deepReorgFork = 100 // Height of the last block shared with the side branch
)

// deepReorgEnv is a node sitting on a canonical chain, together with a valid
// side branch forking off below the live state window, so that the fork point
// state is only available through the retained state histories.
type deepReorgEnv struct {
	node   *node.Node
	eth    *eth.Ethereum
	api    *ConsensusAPI
	canon  []*types.Block // Canonical chain, canon[i] is block i+1
	branch []*types.Block // Side branch, branch[0] is block deepReorgFork+1
}

func newDeepReorgEnv(t *testing.T, branchLen int) *deepReorgEnv {
	t.Helper()

	genesis, canon := generateMergeChain(deepReorgHead, true)

	// Regenerate the chain with a diverging tail. Generation is deterministic,
	// so the shared prefix comes out identical to the canonical chain.
	nonce := uint64(0)
	_, forked, _ := core.GenerateChainWithGenesis(genesis, beacon.New(ethash.NewFaker()), deepReorgFork+branchLen, func(i int, g *core.BlockGen) {
		g.OffsetTime(5)
		g.SetExtra([]byte("test"))
		if i >= deepReorgFork {
			g.SetExtra([]byte("fork"))
		}
		tx, _ := types.SignTx(types.NewTransaction(nonce, common.HexToAddress("0x9a9070028361F7AAbeB3f2F2Dc07F82C4a98A02a"), big.NewInt(1), params.TxGas, big.NewInt(params.InitialBaseFee*2), nil), types.LatestSigner(genesis.Config), testKey)
		g.AddTx(tx)
		nonce++
	})
	if forked[deepReorgFork-1].Hash() != canon[deepReorgFork-1].Hash() {
		t.Fatal("side branch does not share the fork point with the canonical chain")
	}
	if forked[deepReorgFork].Hash() == canon[deepReorgFork].Hash() {
		t.Fatal("side branch does not diverge from the canonical chain")
	}
	n, ethservice := startEthService(t, genesis, canon)
	t.Cleanup(func() { n.Close() })

	// The scenario only makes sense if the fork point state is gone from the
	// live set but can be rebuilt from the state histories.
	fork := canon[deepReorgFork-1]
	if ethservice.BlockChain().HasState(fork.Root()) {
		t.Fatal("fork point state is still live")
	}
	if !ethservice.BlockChain().StateRecoverable(fork.Root()) {
		t.Fatal("fork point state is not recoverable")
	}
	return &deepReorgEnv{
		node:   n,
		eth:    ethservice,
		api:    newConsensusAPIWithoutHeartbeat(ethservice),
		canon:  canon,
		branch: forked[deepReorgFork:],
	}
}

// newPayload feeds the block through the engine API and returns the status.
func (env *deepReorgEnv) newPayload(t *testing.T, block *types.Block) string {
	t.Helper()

	payload := engine.BlockToExecutableData(block, common.Big0, nil, nil).ExecutionPayload
	status, err := env.api.NewPayloadV1(context.Background(), *payload)
	if err != nil {
		t.Fatalf("newPayload for block %d failed: %v", block.NumberU64(), err)
	}
	return status.Status
}

// forkchoice sets the given block as head through the engine API and returns
// the status. Errors are tolerated, a failed update is reported through them.
func (env *deepReorgEnv) forkchoice(block *types.Block) string {
	resp, _ := env.api.ForkchoiceUpdatedV1(context.Background(), engine.ForkchoiceStateV1{HeadBlockHash: block.Hash()}, nil)
	return resp.PayloadStatus.Status
}

// checkHead verifies that the chain head is the given block, that its state is
// available and that the canonical chain can still be extended on top of it.
func (env *deepReorgEnv) checkHead(t *testing.T, want *types.Block) {
	t.Helper()

	chain := env.eth.BlockChain()
	if head := chain.CurrentBlock(); head.Hash() != want.Hash() {
		t.Fatalf("head mismatch: have %d [%x], want %d [%x]", head.Number, head.Hash(), want.NumberU64(), want.Hash())
	}
	if !chain.HasState(want.Root()) {
		t.Fatalf("state of head block %d is missing", want.NumberU64())
	}
	next := emptyChild(chain.Config(), want.Header(), want.Root())
	if status := env.newPayload(t, next); status != engine.VALID {
		t.Fatalf("head block %d cannot be extended: status %s", want.NumberU64(), status)
	}
}

// withRoot returns a copy of the block claiming a different post-state root.
func withRoot(block *types.Block, root common.Hash) *types.Block {
	header := block.Header()
	header.Root = root
	return types.NewBlockWithHeader(header).WithBody(*block.Body())
}

// emptyChild creates a block without transactions on top of the given parent.
// Such a block leaves the state untouched, so its valid post-state root is the
// root of the state it is executed on.
func emptyChild(config *params.ChainConfig, parent *types.Header, root common.Hash) *types.Block {
	return types.NewBlockWithHeader(&types.Header{
		ParentHash:  parent.Hash(),
		UncleHash:   types.EmptyUncleHash,
		Root:        root,
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  common.Big0,
		Number:      new(big.Int).Add(parent.Number, common.Big1),
		GasLimit:    parent.GasLimit,
		Time:        parent.Time + 5,
		BaseFee:     eip1559.CalcBaseFee(config, parent),
	})
}

// TestDeepReorgMultiBlockBranch tests that a side branch forking below the live
// state window, delivered one payload at a time, is adopted on forkchoiceUpdated
// without any peer to sync it from.
func TestDeepReorgMultiBlockBranch(t *testing.T) {
	env := newDeepReorgEnv(t, 25)

	for _, block := range env.branch {
		if status := env.newPayload(t, block); status != engine.ACCEPTED {
			t.Fatalf("side block %d: have status %s, want %s", block.NumberU64(), status, engine.ACCEPTED)
		}
		// Blocks that have not been executed must stay out of the database.
		if env.eth.BlockChain().GetBlockByHash(block.Hash()) != nil {
			t.Fatalf("unexecuted side block %d was written to the database", block.NumberU64())
		}
	}
	head := env.branch[len(env.branch)-1]
	if status := env.forkchoice(head); status != engine.VALID {
		t.Fatalf("forkchoice onto the side branch: have status %s, want %s", status, engine.VALID)
	}
	for _, block := range env.branch {
		if hash := env.eth.BlockChain().GetCanonicalHash(block.NumberU64()); hash != block.Hash() {
			t.Fatalf("side block %d is not canonical", block.NumberU64())
		}
	}
	env.checkHead(t, head)
}

// TestDeepReorgInvalidBlock tests that a side block with a bogus state root is
// never reported valid, and that a failed attempt to reorg onto it leaves the
// node on its previous head with the state intact.
func TestDeepReorgInvalidBlock(t *testing.T) {
	env := newDeepReorgEnv(t, 2)

	var (
		head  = env.canon[len(env.canon)-1]
		bad   = withRoot(env.branch[0], common.HexToHash("0xdeadbeef"))
		child = emptyChild(env.eth.BlockChain().Config(), bad.Header(), bad.Root())
	)
	// The block cannot be executed yet, delivering it again must not turn it
	// into a valid one.
	for i := 0; i < 2; i++ {
		if status := env.newPayload(t, bad); status != engine.ACCEPTED {
			t.Fatalf("delivery %d of the bad block: have status %s, want %s", i, status, engine.ACCEPTED)
		}
	}
	if status := env.newPayload(t, child); status != engine.ACCEPTED {
		t.Fatalf("child of the bad block: have status %s, want %s", status, engine.ACCEPTED)
	}
	if status := env.forkchoice(child); status != engine.INVALID {
		t.Fatalf("forkchoice onto the bad branch: have status %s, want %s", status, engine.INVALID)
	}
	// The verdict must stick for the block and its descendants.
	if status := env.newPayload(t, bad); status != engine.INVALID {
		t.Fatalf("bad block after failed forkchoice: have status %s, want %s", status, engine.INVALID)
	}
	if status := env.newPayload(t, child); status != engine.INVALID {
		t.Fatalf("child after failed forkchoice: have status %s, want %s", status, engine.INVALID)
	}
	if status := env.forkchoice(child); status != engine.INVALID {
		t.Fatalf("repeated forkchoice onto the bad branch: have status %s, want %s", status, engine.INVALID)
	}
	for _, block := range []*types.Block{bad, child} {
		if env.eth.BlockChain().GetBlockByHash(block.Hash()) != nil {
			t.Fatalf("invalid block %d was written to the database", block.NumberU64())
		}
	}
	env.checkHead(t, head)
}

// TestDeepReorgGhostState tests that a side block cannot borrow the state of
// another block by claiming its root: neither the block nor its descendants
// may be accepted without the block having been executed.
func TestDeepReorgGhostState(t *testing.T) {
	head := func(env *deepReorgEnv) *types.Block { return env.canon[len(env.canon)-1] }

	tests := []struct {
		name string
		root func(env *deepReorgEnv) common.Hash
	}{
		// The claimed state is live, a child could be executed on top of it.
		{"live", func(env *deepReorgEnv) common.Hash { return head(env).Root() }},
		// The claimed state can be rebuilt from the state histories.
		{"recoverable", func(env *deepReorgEnv) common.Hash { return env.canon[deepReorgFork+50].Root() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newDeepReorgEnv(t, 1)

			var (
				ghost = withRoot(env.branch[0], tt.root(env))
				child = emptyChild(env.eth.BlockChain().Config(), ghost.Header(), ghost.Root())
			)
			if status := env.newPayload(t, ghost); status == engine.VALID {
				t.Fatal("unexecuted ghost block reported valid")
			}
			if status := env.newPayload(t, child); status == engine.VALID {
				t.Fatal("child of the unexecuted ghost block reported valid")
			}
			for _, block := range []*types.Block{ghost, child} {
				if status := env.forkchoice(block); status == engine.VALID {
					t.Fatalf("forkchoice onto ghost block %d reported valid", block.NumberU64())
				}
			}
			if hash := env.eth.BlockChain().GetCanonicalHash(ghost.NumberU64()); hash == ghost.Hash() {
				t.Fatal("unexecuted ghost block became canonical")
			}
			env.checkHead(t, head(env))
		})
	}
}

// TestDeepReorgMalformedBranch tests that a side branch failing the checks that
// don't need any state is rejected before the state database is rewound to the
// fork point.
func TestDeepReorgMalformedBranch(t *testing.T) {
	env := newDeepReorgEnv(t, 2)

	// Break the header of the second block, the first one is fine.
	header := env.branch[1].Header()
	header.GasLimit *= 2
	bad := types.NewBlockWithHeader(header).WithBody(*env.branch[1].Body())

	for _, block := range []*types.Block{env.branch[0], bad} {
		if status := env.newPayload(t, block); status != engine.ACCEPTED {
			t.Fatalf("side block %d: have status %s, want %s", block.NumberU64(), status, engine.ACCEPTED)
		}
	}
	if status := env.forkchoice(bad); status != engine.INVALID {
		t.Fatalf("forkchoice onto the malformed branch: have status %s, want %s", status, engine.INVALID)
	}
	// The fork point state is still only available through the histories, so
	// the state database was left alone.
	fork := env.canon[deepReorgFork-1]
	if env.eth.BlockChain().HasState(fork.Root()) || !env.eth.BlockChain().StateRecoverable(fork.Root()) {
		t.Fatal("state database was rewound for a malformed branch")
	}
	if env.eth.BlockChain().GetBlockByHash(env.branch[0].Hash()) != nil {
		t.Fatal("side block was executed for a malformed branch")
	}
	env.checkHead(t, env.canon[len(env.canon)-1])
}

// TestBlockStashLimits tests that the stash of held back side blocks evicts
// the oldest entries once it exceeds its capacity.
func TestBlockStashLimits(t *testing.T) {
	var (
		stash  = newBlockStash()
		blocks types.Blocks
	)
	for i := 0; i < maxStashedBlocks+10; i++ {
		block := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(int64(i))})
		blocks = append(blocks, block)

		stash.put(block)
		stash.put(block) // Duplicates must not be tracked twice
	}
	for i, block := range blocks {
		if have, want := stash.get(block.Hash()) != nil, i >= 10; have != want {
			t.Fatalf("block %d: tracked %v, want %v", i, have, want)
		}
	}
	stash.remove(blocks)
	if len(stash.blocks) != 0 || len(stash.order) != 0 || stash.size != 0 {
		t.Fatalf("stash not empty: %d blocks, %d hashes, size %d", len(stash.blocks), len(stash.order), stash.size)
	}
}

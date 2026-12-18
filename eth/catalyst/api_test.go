// Copyright 2021 The go-ethereum Authors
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
	"bytes"
	"context"
	"crypto/ecdsa"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/internal/testrand"
	"github.com/ethereum/go-ethereum/internal/version"
	"github.com/ethereum/go-ethereum/miner"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

var (
	// testKey is a private key to use for funding a tester account.
	testKey, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")

	// testAddr is the Ethereum address of the tester account.
	testAddr = crypto.PubkeyToAddress(testKey.PublicKey)

	testBalance = big.NewInt(2e18)
)

func generateMergeChain(n int, merged bool) (*core.Genesis, []*types.Block) {
	config := *params.AllEthashProtocolChanges
	engine := beacon.New(ethash.NewFaker())
	if merged {
		config.TerminalTotalDifficulty = common.Big0
		config.MergeNetsplitBlock = common.Big0
	} else {
		// When !merged, the tests expect the next block after the generated chain to be in PoS.
		config.MergeNetsplitBlock = big.NewInt(int64(n + 1))
	}

	genesis := &core.Genesis{
		Config: &config,
		Alloc: types.GenesisAlloc{
			testAddr:                  {Balance: testBalance},
			params.BeaconRootsAddress: {Balance: common.Big0, Code: common.Hex2Bytes("3373fffffffffffffffffffffffffffffffffffffffe14604457602036146024575f5ffd5b620180005f350680545f35146037575f5ffd5b6201800001545f5260205ff35b6201800042064281555f359062018000015500")},
			config.DepositContractAddress: {
				// Simple deposit generator, source: https://gist.github.com/lightclient/54abb2af2465d6969fa6d1920b9ad9d7
				Code:    common.Hex2Bytes("6080604052366103aa575f603067ffffffffffffffff811115610025576100246103ae565b5b6040519080825280601f01601f1916602001820160405280156100575781602001600182028036833780820191505090505b5090505f8054906101000a900460ff1660f81b815f8151811061007d5761007c6103db565b5b60200101907effffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff191690815f1a9053505f602067ffffffffffffffff8111156100c7576100c66103ae565b5b6040519080825280601f01601f1916602001820160405280156100f95781602001600182028036833780820191505090505b5090505f8054906101000a900460ff1660f81b815f8151811061011f5761011e6103db565b5b60200101907effffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff191690815f1a9053505f600867ffffffffffffffff811115610169576101686103ae565b5b6040519080825280601f01601f19166020018201604052801561019b5781602001600182028036833780820191505090505b5090505f8054906101000a900460ff1660f81b815f815181106101c1576101c06103db565b5b60200101907effffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff191690815f1a9053505f606067ffffffffffffffff81111561020b5761020a6103ae565b5b6040519080825280601f01601f19166020018201604052801561023d5781602001600182028036833780820191505090505b5090505f8054906101000a900460ff1660f81b815f81518110610263576102626103db565b5b60200101907effffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff191690815f1a9053505f600867ffffffffffffffff8111156102ad576102ac6103ae565b5b6040519080825280601f01601f1916602001820160405280156102df5781602001600182028036833780820191505090505b5090505f8054906101000a900460ff1660f81b815f81518110610305576103046103db565b5b60200101907effffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff191690815f1a9053505f8081819054906101000a900460ff168092919061035090610441565b91906101000a81548160ff021916908360ff160217905550507f649bbc62d0e31342afea4e5cd82d4049e7e1ee912fc0889aa790803be39038c585858585856040516103a09594939291906104d9565b60405180910390a1005b5f80fd5b7f4e487b71000000000000000000000000000000000000000000000000000000005f52604160045260245ffd5b7f4e487b71000000000000000000000000000000000000000000000000000000005f52603260045260245ffd5b7f4e487b71000000000000000000000000000000000000000000000000000000005f52601160045260245ffd5b5f60ff82169050919050565b5f61044b82610435565b915060ff820361045e5761045d610408565b5b600182019050919050565b5f81519050919050565b5f82825260208201905092915050565b8281835e5f83830152505050565b5f601f19601f8301169050919050565b5f6104ab82610469565b6104b58185610473565b93506104c5818560208601610483565b6104ce81610491565b840191505092915050565b5f60a0820190508181035f8301526104f181886104a1565b9050818103602083015261050581876104a1565b9050818103604083015261051981866104a1565b9050818103606083015261052d81856104a1565b9050818103608083015261054181846104a1565b9050969550505050505056fea26469706673582212208569967e58690162d7d6fe3513d07b393b4c15e70f41505cbbfd08f53eba739364736f6c63430008190033"),
				Nonce:   0,
				Balance: big.NewInt(0),
			},
			// The post-shanghai forks issue system calls into these contracts on
			// every block, and an empty one invalidates the block, so they have
			// to be present from genesis. The alloc feeds the genesis hash, so
			// they cannot be added after the chain has been generated.
			params.HistoryStorageAddress:       {Nonce: 1, Code: params.HistoryStorageCode, Balance: common.Big0},
			params.WithdrawalQueueAddress:      {Nonce: 1, Code: params.WithdrawalQueueCode, Balance: common.Big0},
			params.ConsolidationQueueAddress:   {Nonce: 1, Code: params.ConsolidationQueueCode, Balance: common.Big0},
			params.BuilderDepositAddress:       {Nonce: 1, Code: params.BuilderDepositCode, Balance: common.Big0},
			params.BuilderExitAddress:          {Nonce: 1, Code: params.BuilderExitCode, Balance: common.Big0},
			params.DeterministicFactoryAddress: {Nonce: 1, Code: params.DeterministicFactoryCode, Balance: common.Big0},
		},
		ExtraData:  []byte("test genesis"),
		Timestamp:  9000,
		BaseFee:    big.NewInt(params.InitialBaseFee),
		Difficulty: big.NewInt(0),
	}
	testNonce := uint64(0)
	generate := func(i int, g *core.BlockGen) {
		g.OffsetTime(5)
		g.SetExtra([]byte("test"))
		tx, _ := types.SignTx(types.NewTransaction(testNonce, common.HexToAddress("0x9a9070028361F7AAbeB3f2F2Dc07F82C4a98A02a"), big.NewInt(1), params.TxGas, big.NewInt(params.InitialBaseFee*2), nil), types.LatestSigner(&config), testKey)
		g.AddTx(tx)
		testNonce++
	}
	_, blocks, _ := core.GenerateChainWithGenesis(genesis, engine, n, generate)

	if !merged {
		totalDifficulty := big.NewInt(0)
		for _, b := range blocks {
			totalDifficulty.Add(totalDifficulty, b.Difficulty())
		}
		config.TerminalTotalDifficulty = totalDifficulty
	}
	return genesis, blocks
}

func TestEth2AssembleBlock(t *testing.T) {
	genesis, blocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)
	signer := types.NewEIP155Signer(ethservice.BlockChain().Config().ChainID)
	tx, err := types.SignTx(types.NewTransaction(uint64(10), blocks[9].Coinbase(), big.NewInt(1000), params.TxGas, big.NewInt(params.InitialBaseFee), nil), signer, testKey)
	if err != nil {
		t.Fatalf("error signing transaction, err=%v", err)
	}
	ethservice.TxPool().Add([]*types.Transaction{tx}, true)
	blockParams := engine.PayloadAttributes{
		Timestamp: blocks[9].Time() + 5,
	}
	// The miner needs to pick up on the txs in the pool, so a few retries might be
	// needed.
	if _, testErr := assembleWithTransactions(api, blocks[9].Hash(), &blockParams, 1); testErr != nil {
		t.Fatal(testErr)
	}
}

// assembleWithTransactions tries to assemble a block, retrying until it has 'want',
// number of transactions in it, or it has retried three times.
func assembleWithTransactions(api *ConsensusAPI, parentHash common.Hash, params *engine.PayloadAttributes, want int) (execData *engine.ExecutableData, err error) {
	for retries := 3; retries > 0; retries-- {
		execData, err = assembleBlock(api, parentHash, params)
		if err != nil {
			return nil, err
		}
		if have, want := len(execData.Transactions), want; have != want {
			err = fmt.Errorf("invalid number of transactions, have %d want %d", have, want)
			continue
		}
		return execData, nil
	}
	return nil, err
}

func TestEth2AssembleBlockWithAnotherBlocksTxs(t *testing.T) {
	genesis, blocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, blocks[:9])
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// Put the 10th block's tx in the pool and produce a new block
	txs := blocks[9].Transactions()
	api.eth.TxPool().Add(txs, true)
	blockParams := engine.PayloadAttributes{
		Timestamp: blocks[8].Time() + 5,
	}
	// The miner needs to pick up on the txs in the pool, so a few retries might be
	// needed.
	if _, err := assembleWithTransactions(api, blocks[8].Hash(), &blockParams, blocks[9].Transactions().Len()); err != nil {
		t.Fatal(err)
	}
}

func TestEth2PrepareAndGetPayload(t *testing.T) {
	genesis, blocks := generateMergeChain(10, false)
	// We need to properly set the terminal total difficulty
	genesis.Config.TerminalTotalDifficulty.Sub(genesis.Config.TerminalTotalDifficulty, blocks[9].Difficulty())
	n, ethservice := startEthService(t, genesis, blocks[:9])
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// Put the 10th block's tx in the pool and produce a new block
	txs := blocks[9].Transactions()
	ethservice.TxPool().Add(txs, true)
	blockParams := engine.PayloadAttributes{
		Timestamp: blocks[8].Time() + 5,
	}
	fcState := engine.ForkchoiceStateV1{
		HeadBlockHash:      blocks[8].Hash(),
		SafeBlockHash:      common.Hash{},
		FinalizedBlockHash: common.Hash{},
	}
	_, err := api.ForkchoiceUpdatedV1(context.Background(), fcState, &blockParams)
	if err != nil {
		t.Fatalf("error preparing payload, err=%v", err)
	}
	// give the payload some time to be built
	payloadID := (&miner.BuildPayloadArgs{
		Parent:       fcState.HeadBlockHash,
		Timestamp:    blockParams.Timestamp,
		FeeRecipient: blockParams.SuggestedFeeRecipient,
		Random:       blockParams.Random,
		BeaconRoot:   blockParams.BeaconRoot,
		Version:      engine.PayloadV1,
	}).Id()
	execData, err := api.getPayload(payloadID, true, nil, nil)
	if err != nil {
		t.Fatalf("error getting payload, err=%v", err)
	}
	if len(execData.ExecutionPayload.Transactions) != blocks[9].Transactions().Len() {
		t.Fatalf("invalid number of transactions %d != 1", len(execData.ExecutionPayload.Transactions))
	}
	// Test invalid payloadID
	var invPayload engine.PayloadID
	copy(invPayload[:], payloadID[:])
	invPayload[0] = ^invPayload[0]
	_, err = api.GetPayloadV1(invPayload)
	if err == nil {
		t.Fatal("expected error retrieving invalid payload")
	}
}

func checkLogEvents(t *testing.T, logsCh <-chan []*types.Log, rmLogsCh <-chan core.RemovedLogsEvent, wantNew, wantRemoved int) {
	t.Helper()

	if len(logsCh) != wantNew {
		t.Fatalf("wrong number of log events: got %d, want %d", len(logsCh), wantNew)
	}
	if len(rmLogsCh) != wantRemoved {
		t.Fatalf("wrong number of removed log events: got %d, want %d", len(rmLogsCh), wantRemoved)
	}
	// Drain events.
	for i := 0; i < len(logsCh); i++ {
		<-logsCh
	}
	for i := 0; i < len(rmLogsCh); i++ {
		<-rmLogsCh
	}
}

func TestInvalidPayloadTimestamp(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	var (
		api    = newConsensusAPIWithoutHeartbeat(ethservice)
		parent = ethservice.BlockChain().CurrentBlock()
	)
	tests := []struct {
		time      uint64
		shouldErr bool
	}{
		{0, true},
		{parent.Time, true},
		{parent.Time - 1, true},
		{parent.Time + 1, false},
		{uint64(time.Now().Unix()) + uint64(time.Minute), false},
	}

	for i, test := range tests {
		t.Run(fmt.Sprintf("Timestamp test: %v", i), func(t *testing.T) {
			params := engine.PayloadAttributes{
				Timestamp:             test.time,
				Random:                crypto.Keccak256Hash([]byte{byte(123)}),
				SuggestedFeeRecipient: parent.Coinbase,
			}
			fcState := engine.ForkchoiceStateV1{
				HeadBlockHash:      parent.Hash(),
				SafeBlockHash:      common.Hash{},
				FinalizedBlockHash: common.Hash{},
			}
			_, err := api.ForkchoiceUpdatedV1(context.Background(), fcState, &params)
			if test.shouldErr && err == nil {
				t.Fatalf("expected error preparing payload with invalid timestamp, err=%v", err)
			} else if !test.shouldErr && err != nil {
				t.Fatalf("error preparing payload with valid timestamp, err=%v", err)
			}
		})
	}
}

func TestEth2NewBlock(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	var (
		api    = newConsensusAPIWithoutHeartbeat(ethservice)
		parent = preMergeBlocks[len(preMergeBlocks)-1]

		// This EVM code generates a log when the contract is created.
		logCode = common.Hex2Bytes("60606040525b7f24ec1d3ff24c2f6ff210738839dbc339cd45a5294d85c79361016243157aae7b60405180905060405180910390a15b600a8060416000396000f360606040526008565b00")
	)
	// The event channels.
	newLogCh := make(chan []*types.Log, 10)
	rmLogsCh := make(chan core.RemovedLogsEvent, 10)
	ethservice.BlockChain().SubscribeLogsEvent(newLogCh)
	ethservice.BlockChain().SubscribeRemovedLogsEvent(rmLogsCh)

	for i := 0; i < 10; i++ {
		statedb, _ := ethservice.BlockChain().StateAt(parent.Root(), parent.Number(), parent.Time())
		nonce := statedb.GetNonce(testAddr)
		tx, _ := types.SignTx(types.NewContractCreation(nonce, new(big.Int), 1000000, big.NewInt(2*params.InitialBaseFee), logCode), types.LatestSigner(ethservice.BlockChain().Config()), testKey)
		ethservice.TxPool().Add([]*types.Transaction{tx}, true)

		execData, err := assembleWithTransactions(api, parent.Hash(), &engine.PayloadAttributes{
			Timestamp: parent.Time() + 5,
		}, 1)
		if err != nil {
			t.Fatalf("Failed to create the executable data, block %d: %v", i, err)
		}
		block, err := engine.ExecutableDataToBlock(*execData, nil, nil, nil)
		if err != nil {
			t.Fatalf("Failed to convert executable data to block %v", err)
		}
		newResp, err := api.NewPayloadV1(context.Background(), *execData)
		switch {
		case err != nil:
			t.Fatalf("Failed to insert block: %v", err)
		case newResp.Status != "VALID":
			t.Fatalf("Failed to insert block: %v", newResp.Status)
		case ethservice.BlockChain().CurrentBlock().Number.Uint64() != block.NumberU64()-1:
			t.Fatalf("Chain head shouldn't be updated")
		}
		checkLogEvents(t, newLogCh, rmLogsCh, 0, 0)
		fcState := engine.ForkchoiceStateV1{
			HeadBlockHash:      block.Hash(),
			SafeBlockHash:      block.Hash(),
			FinalizedBlockHash: block.Hash(),
		}
		if _, err := api.ForkchoiceUpdatedV1(context.Background(), fcState, nil); err != nil {
			t.Fatalf("Failed to insert block: %v", err)
		}
		if have, want := ethservice.BlockChain().CurrentBlock().Number.Uint64(), block.NumberU64(); have != want {
			t.Fatalf("Chain head should be updated, have %d want %d", have, want)
		}
		checkLogEvents(t, newLogCh, rmLogsCh, 1, 0)

		parent = block
	}

	// Introduce fork chain
	var (
		head = ethservice.BlockChain().CurrentBlock().Number.Uint64()
	)
	parent = preMergeBlocks[len(preMergeBlocks)-1]
	for i := 0; i < 10; i++ {
		execData, err := assembleBlock(api, parent.Hash(), &engine.PayloadAttributes{
			Timestamp: parent.Time() + 6,
		})
		if err != nil {
			t.Fatalf("Failed to create the executable data %v", err)
		}
		block, err := engine.ExecutableDataToBlock(*execData, nil, nil, nil)
		if err != nil {
			t.Fatalf("Failed to convert executable data to block %v", err)
		}
		newResp, err := api.NewPayloadV1(context.Background(), *execData)
		if err != nil || newResp.Status != "VALID" {
			t.Fatalf("Failed to insert block: %v", err)
		}
		if ethservice.BlockChain().CurrentBlock().Number.Uint64() != head {
			t.Fatalf("Chain head shouldn't be updated")
		}

		fcState := engine.ForkchoiceStateV1{
			HeadBlockHash:      block.Hash(),
			SafeBlockHash:      block.Hash(),
			FinalizedBlockHash: block.Hash(),
		}
		if _, err := api.ForkchoiceUpdatedV1(context.Background(), fcState, nil); err != nil {
			t.Fatalf("Failed to insert block: %v", err)
		}
		if ethservice.BlockChain().CurrentBlock().Number.Uint64() != block.NumberU64() {
			t.Fatalf("Chain head should be updated")
		}
		parent, head = block, block.NumberU64()
	}
}

func TestEth2DeepReorg(t *testing.T) {
	// TODO (MariusVanDerWijden) TestEth2DeepReorg is currently broken, because it tries to reorg
	// before the totalTerminalDifficulty threshold
	/*
		genesis, preMergeBlocks := generateMergeChain(core.TriesInMemory * 2, false)
		n, ethservice := startEthService(t, genesis, preMergeBlocks)
		defer n.Close()

		var (
			api    = NewConsensusAPI(ethservice, nil)
			parent = preMergeBlocks[len(preMergeBlocks)-core.TriesInMemory-1]
			head   = ethservice.BlockChain().CurrentBlock().Number.Uint64()()
		)
		if ethservice.BlockChain().HasBlockAndState(parent.Hash(), parent.NumberU64()) {
			t.Errorf("Block %d not pruned", parent.NumberU64())
		}
		for i := 0; i < 10; i++ {
			execData, err := api.assembleBlock(AssembleBlockParams{
				ParentHash: parent.Hash(),
				Timestamp:  parent.Time() + 5,
			})
			if err != nil {
				t.Fatalf("Failed to create the executable data %v", err)
			}
			block, err := ExecutableDataToBlock(ethservice.BlockChain().Config(), parent.Header(), *execData)
			if err != nil {
				t.Fatalf("Failed to convert executable data to block %v", err)
			}
			newResp, err := api.ExecutePayload(*execData)
			if err != nil || newResp.Status != "VALID" {
				t.Fatalf("Failed to insert block: %v", err)
			}
			if ethservice.BlockChain().CurrentBlock().Number.Uint64()() != head {
				t.Fatalf("Chain head shouldn't be updated")
			}
			if err := api.setHead(block.Hash()); err != nil {
				t.Fatalf("Failed to set head: %v", err)
			}
			if ethservice.BlockChain().CurrentBlock().Number.Uint64()() != block.NumberU64() {
				t.Fatalf("Chain head should be updated")
			}
			parent, head = block, block.NumberU64()
		}
	*/
}

// startEthService creates a full node instance for testing. The default test
// configuration can be adjusted through optional modifier functions.
func startEthService(t testing.TB, genesis *core.Genesis, blocks []*types.Block, mods ...func(*ethconfig.Config)) (*node.Node, *eth.Ethereum) {
	t.Helper()

	n, err := node.New(&node.Config{
		P2P: p2p.Config{
			ListenAddr:  "0.0.0.0:0",
			NoDiscovery: true,
			MaxPeers:    25,
		}})
	if err != nil {
		t.Fatal("can't create node:", err)
	}

	ethcfg := &ethconfig.Config{
		Genesis:        genesis,
		SyncMode:       ethconfig.FullSync,
		TrieTimeout:    time.Minute,
		TrieDirtyCache: 256,
		TrieCleanCache: 256,
		Miner:          miner.DefaultConfig,
	}
	for _, mod := range mods {
		mod(ethcfg)
	}
	ethservice, err := eth.New(n, ethcfg)
	if err != nil {
		t.Fatal("can't create eth service:", err)
	}
	if err := n.Start(); err != nil {
		t.Fatal("can't start node:", err)
	}
	if _, err := ethservice.BlockChain().InsertChain(blocks); err != nil {
		n.Close()
		t.Fatal("can't import test blocks:", err)
	}
	if err := ethservice.TxPool().Sync(); err != nil {
		t.Fatal("failed to sync txpool after initial blockchain import:", err)
	}

	ethservice.SetSynced()
	return n, ethservice
}

// TestForkchoiceUpdatedReorgDepthLimit tests that forkchoiceUpdated refuses to
// rewind the chain head to a canonical ancestor deeper than the configured
// EngineMaxReorgDepth, and that the limit can be lifted via the configuration.
func TestForkchoiceUpdatedReorgDepthLimit(t *testing.T) {
	genesis, blocks := generateMergeChain(10, true)

	t.Run("limited", func(t *testing.T) {
		n, ethservice := startEthService(t, genesis, blocks, func(cfg *ethconfig.Config) {
			cfg.EngineMaxReorgDepth = 5
		})
		defer n.Close()

		api := newConsensusAPIWithoutHeartbeat(ethservice)

		// Rewinding the head a few blocks within the limit is accepted.
		shallow := engine.ForkchoiceStateV1{HeadBlockHash: blocks[6].Hash()}
		if _, err := api.ForkchoiceUpdatedV1(context.Background(), shallow, nil); err != nil {
			t.Fatalf("rewind within reorg depth limit failed: %v", err)
		}
		if head := ethservice.BlockChain().CurrentBlock().Number.Uint64(); head != blocks[6].NumberU64() {
			t.Fatalf("chain head not rewound: have %d, want %d", head, blocks[6].NumberU64())
		}
		// Rewinding beyond the limit is refused.
		deep := engine.ForkchoiceStateV1{HeadBlockHash: genesis.ToBlock().Hash()}
		_, err := api.ForkchoiceUpdatedV1(context.Background(), deep, nil)
		var apiErr *engine.EngineAPIError
		if !errors.As(err, &apiErr) || apiErr.ErrorCode() != engine.TooDeepReorg.ErrorCode() {
			t.Fatalf("rewind beyond reorg depth limit: have error %v, want %v", err, engine.TooDeepReorg)
		}
	})
	t.Run("unlimited", func(t *testing.T) {
		n, ethservice := startEthService(t, genesis, blocks, func(cfg *ethconfig.Config) {
			cfg.EngineMaxReorgDepth = 0 // no limit
		})
		defer n.Close()

		api := newConsensusAPIWithoutHeartbeat(ethservice)

		update := engine.ForkchoiceStateV1{HeadBlockHash: genesis.ToBlock().Hash()}
		if _, err := api.ForkchoiceUpdatedV1(context.Background(), update, nil); err != nil {
			t.Fatalf("rewind with disabled reorg depth limit failed: %v", err)
		}
		if head := ethservice.BlockChain().CurrentBlock().Number.Uint64(); head != 0 {
			t.Fatalf("chain head not rewound to genesis: have %d, want 0", head)
		}
	})
}

// TestForkchoiceUpdatedCanonicalAboveHead tests that forkchoiceUpdated moves the
// head forward onto a block that the canonical index already holds above the
// current head, the state an unclean shutdown leaves behind when the unpersisted
// state is dropped. Such a move is not a reorg and must not trip the depth limit.
func TestForkchoiceUpdatedCanonicalAboveHead(t *testing.T) {
	genesis, blocks := generateMergeChain(10, true)
	n, ethservice := startEthService(t, genesis, blocks, func(cfg *ethconfig.Config) {
		cfg.EngineMaxReorgDepth = 5
	})
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// Rewind the head, then restore the canonical index above it.
	rewind := engine.ForkchoiceStateV1{HeadBlockHash: blocks[6].Hash()}
	if _, err := api.ForkchoiceUpdatedV1(context.Background(), rewind, nil); err != nil {
		t.Fatalf("rewind failed: %v", err)
	}
	for _, block := range blocks[7:] {
		rawdb.WriteCanonicalHash(ethservice.ChainDb(), block.Hash(), block.NumberU64())
	}
	update := engine.ForkchoiceStateV1{HeadBlockHash: blocks[9].Hash()}
	if _, err := api.ForkchoiceUpdatedV1(context.Background(), update, nil); err != nil {
		t.Fatalf("forward update onto the canonical index failed: %v", err)
	}
	if head := ethservice.BlockChain().CurrentBlock().Number.Uint64(); head != blocks[9].NumberU64() {
		t.Fatalf("chain head not advanced: have %d, want %d", head, blocks[9].NumberU64())
	}
}

func TestForkchoiceUpdatedAncestry(t *testing.T) {
	genesis, blocks := generateMergeChain(4, true)
	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)
	chain := ethservice.BlockChain()
	initial := engine.ForkchoiceStateV1{
		HeadBlockHash:      blocks[3].Hash(),
		SafeBlockHash:      blocks[1].Hash(),
		FinalizedBlockHash: chain.Genesis().Hash(),
	}
	if _, err := api.ForkchoiceUpdatedV1(t.Context(), initial, nil); err != nil {
		t.Fatalf("set initial forkchoice state: %v", err)
	}
	_, side, _ := core.GenerateChainWithGenesis(genesis, beacon.New(ethash.NewFaker()), 3, func(_ int, b *core.BlockGen) {
		b.SetExtra([]byte("side chain"))
	})
	for _, block := range side {
		if _, err := chain.InsertBlockWithoutSetHead(t.Context(), block, false); err != nil {
			t.Fatalf("insert side block %d: %v", block.NumberU64(), err)
		}
	}
	checkState := func(want engine.ForkchoiceStateV1) {
		t.Helper()
		for _, entry := range []struct {
			name string
			have *types.Header
			want common.Hash
		}{
			{"head", chain.CurrentBlock(), want.HeadBlockHash},
			{"safe", chain.CurrentSafeBlock(), want.SafeBlockHash},
			{"finalized", chain.CurrentFinalBlock(), want.FinalizedBlockHash},
		} {
			if entry.have == nil {
				t.Fatalf("missing %s block, want %v", entry.name, entry.want)
			}
			if hash := entry.have.Hash(); hash != entry.want {
				t.Fatalf("%s block: have %v, want %v", entry.name, hash, entry.want)
			}
		}
	}
	for _, update := range []engine.ForkchoiceStateV1{
		// The head is on the side chain and finalized is on the original chain.
		{HeadBlockHash: side[2].Hash(), FinalizedBlockHash: blocks[0].Hash()},

		// Finalized is a descendant of the requested head on the canonical chain.
		{HeadBlockHash: blocks[1].Hash(), FinalizedBlockHash: blocks[2].Hash()},

		// Finalized is on the head's chain. Safe is on the original chain.
		{HeadBlockHash: side[2].Hash(), SafeBlockHash: initial.SafeBlockHash, FinalizedBlockHash: side[0].Hash()},
	} {
		_, err := api.ForkchoiceUpdatedV1(t.Context(), update, nil)
		var apiErr *engine.EngineAPIError
		if !errors.As(err, &apiErr) || apiErr.ErrorCode() != engine.InvalidForkChoiceState.ErrorCode() {
			t.Fatalf("unexpected forkchoice error: have %v, want %v", err, engine.InvalidForkChoiceState)
		}
		checkState(initial)
	}
	valid := engine.ForkchoiceStateV1{
		HeadBlockHash:      side[2].Hash(),
		SafeBlockHash:      side[1].Hash(),
		FinalizedBlockHash: side[0].Hash(),
	}
	if resp, err := api.ForkchoiceUpdatedV1(t.Context(), valid, nil); err != nil || resp.PayloadStatus.Status != engine.VALID {
		t.Fatalf("valid forkchoice update: status %s, error %v", resp.PayloadStatus.Status, err)
	}
	checkState(valid)
}

func TestFullAPI(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	var (
		parent = ethservice.BlockChain().CurrentBlock()
		// This EVM code generates a log when the contract is created.
		logCode = common.Hex2Bytes("60606040525b7f24ec1d3ff24c2f6ff210738839dbc339cd45a5294d85c79361016243157aae7b60405180905060405180910390a15b600a8060416000396000f360606040526008565b00")
	)

	callback := func(parent *types.Header) {
		statedb, _ := ethservice.BlockChain().StateAt(parent.Root, parent.Number, parent.Time)
		nonce := statedb.GetNonce(testAddr)
		tx, _ := types.SignTx(types.NewContractCreation(nonce, new(big.Int), 1000000, big.NewInt(2*params.InitialBaseFee), logCode), types.LatestSigner(ethservice.BlockChain().Config()), testKey)
		ethservice.TxPool().Add([]*types.Transaction{tx}, false)
	}

	setupBlocks(t, ethservice, 10, parent, callback, nil, nil)
}

func setupBlocks(t *testing.T, ethservice *eth.Ethereum, n int, parent *types.Header, callback func(parent *types.Header), withdrawals [][]*types.Withdrawal, beaconRoots []common.Hash) []*types.Header {
	api := newConsensusAPIWithoutHeartbeat(ethservice)
	var blocks []*types.Header
	for i := 0; i < n; i++ {
		callback(parent)
		var w []*types.Withdrawal
		if withdrawals != nil {
			w = withdrawals[i]
		}
		var h *common.Hash
		if beaconRoots != nil {
			h = &beaconRoots[i]
		}

		envelope := getNewEnvelope(t, api, parent, w, h)
		execResp, err := api.newPayload(context.Background(), *envelope.ExecutionPayload, []common.Hash{}, h, envelope.Requests, false)
		if err != nil {
			t.Fatalf("can't execute payload: %v", err)
		}
		if execResp.Status != engine.VALID {
			t.Fatalf("invalid status: %v %s", execResp.Status, *execResp.ValidationError)
		}
		payload := envelope.ExecutionPayload
		fcState := engine.ForkchoiceStateV1{
			HeadBlockHash:      payload.BlockHash,
			SafeBlockHash:      payload.ParentHash,
			FinalizedBlockHash: payload.ParentHash,
		}
		if _, err := api.ForkchoiceUpdatedV1(context.Background(), fcState, nil); err != nil {
			t.Fatalf("Failed to insert block: %v", err)
		}
		if ethservice.BlockChain().CurrentBlock().Number.Uint64() != payload.Number {
			t.Fatal("Chain head should be updated")
		}
		if ethservice.BlockChain().CurrentFinalBlock().Number.Uint64() != payload.Number-1 {
			t.Fatal("Finalized block should be updated")
		}
		parent = ethservice.BlockChain().CurrentBlock()
		blocks = append(blocks, parent)
	}
	return blocks
}

func TestExchangeTransitionConfig(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	// invalid ttd
	api := newConsensusAPIWithoutHeartbeat(ethservice)
	config := engine.TransitionConfigurationV1{
		TerminalTotalDifficulty: (*hexutil.Big)(big.NewInt(0)),
		TerminalBlockHash:       common.Hash{},
		TerminalBlockNumber:     0,
	}
	if _, err := api.ExchangeTransitionConfigurationV1(config); err == nil {
		t.Fatal("expected error on invalid config, invalid ttd")
	}
	// invalid terminal block hash
	config = engine.TransitionConfigurationV1{
		TerminalTotalDifficulty: (*hexutil.Big)(genesis.Config.TerminalTotalDifficulty),
		TerminalBlockHash:       common.Hash{1},
		TerminalBlockNumber:     0,
	}
	if _, err := api.ExchangeTransitionConfigurationV1(config); err == nil {
		t.Fatal("expected error on invalid config, invalid hash")
	}
	// valid config
	config = engine.TransitionConfigurationV1{
		TerminalTotalDifficulty: (*hexutil.Big)(genesis.Config.TerminalTotalDifficulty),
		TerminalBlockHash:       common.Hash{},
		TerminalBlockNumber:     0,
	}
	if _, err := api.ExchangeTransitionConfigurationV1(config); err != nil {
		t.Fatalf("expected no error on valid config, got %v", err)
	}
	// valid config
	config = engine.TransitionConfigurationV1{
		TerminalTotalDifficulty: (*hexutil.Big)(genesis.Config.TerminalTotalDifficulty),
		TerminalBlockHash:       preMergeBlocks[5].Hash(),
		TerminalBlockNumber:     6,
	}
	if _, err := api.ExchangeTransitionConfigurationV1(config); err != nil {
		t.Fatalf("expected no error on valid config, got %v", err)
	}
}

/*
TestNewPayloadOnInvalidChain sets up a valid chain and tries to feed blocks
from an invalid chain to test if latestValidHash (LVH) works correctly.

We set up the following chain where P1 ... Pn and P1” are valid while
P1' is invalid.
We expect
(1) The LVH to point to the current inserted payload if it was valid.
(2) The LVH to point to the valid parent on an invalid payload (if the parent is available).
(3) If the parent is unavailable, the LVH should not be set.

	CommonAncestor◄─▲── P1 ◄── P2  ◄─ P3  ◄─ ... ◄─ Pn
	                │
	                └── P1' ◄─ P2' ◄─ P3' ◄─ ... ◄─ Pn'
	                │
	                └── P1''
*/
func TestNewPayloadOnInvalidChain(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	var (
		api    = newConsensusAPIWithoutHeartbeat(ethservice)
		parent = ethservice.BlockChain().CurrentBlock()
		signer = types.LatestSigner(ethservice.BlockChain().Config())
		// This EVM code generates a log when the contract is created.
		logCode = common.Hex2Bytes("60606040525b7f24ec1d3ff24c2f6ff210738839dbc339cd45a5294d85c79361016243157aae7b60405180905060405180910390a15b600a8060416000396000f360606040526008565b00")
	)
	for i := 0; i < 10; i++ {
		statedb, _ := ethservice.BlockChain().StateAt(parent.Root, parent.Number, parent.Time)
		tx := types.MustSignNewTx(testKey, signer, &types.LegacyTx{
			Nonce:    statedb.GetNonce(testAddr),
			Value:    new(big.Int),
			Gas:      1000000,
			GasPrice: big.NewInt(2 * params.InitialBaseFee),
			Data:     logCode,
		})
		ethservice.TxPool().Add([]*types.Transaction{tx}, true)
		var (
			params = engine.PayloadAttributes{
				Timestamp:             parent.Time + 1,
				Random:                crypto.Keccak256Hash([]byte{byte(i)}),
				SuggestedFeeRecipient: parent.Coinbase,
			}
			fcState = engine.ForkchoiceStateV1{
				HeadBlockHash:      parent.Hash(),
				SafeBlockHash:      common.Hash{},
				FinalizedBlockHash: common.Hash{},
			}
			payload *engine.ExecutionPayloadEnvelope
			resp    engine.ForkChoiceResponse
			err     error
		)
		for i := 0; ; i++ {
			if resp, err = api.ForkchoiceUpdatedV1(context.Background(), fcState, &params); err != nil {
				t.Fatalf("error preparing payload, err=%v", err)
			}
			if resp.PayloadStatus.Status != engine.VALID {
				t.Fatalf("error preparing payload, invalid status: %v", resp.PayloadStatus.Status)
			}
			// give the payload some time to be built
			if payload, err = api.getPayload(*resp.PayloadID, true, nil, nil); err != nil {
				t.Fatalf("can't get payload: %v", err)
			}
			if len(payload.ExecutionPayload.Transactions) > 0 {
				break
			}
			// No luck this time we need to update the params and try again.
			params.Timestamp = params.Timestamp + 1
			if i > 10 {
				t.Fatalf("payload should not be empty")
			}
		}
		execResp, err := api.NewPayloadV1(context.Background(), *payload.ExecutionPayload)
		if err != nil {
			t.Fatalf("can't execute payload: %v", err)
		}
		if execResp.Status != engine.VALID {
			t.Fatalf("invalid status: %v", execResp.Status)
		}
		fcState = engine.ForkchoiceStateV1{
			HeadBlockHash:      payload.ExecutionPayload.BlockHash,
			SafeBlockHash:      payload.ExecutionPayload.ParentHash,
			FinalizedBlockHash: payload.ExecutionPayload.ParentHash,
		}
		if _, err := api.ForkchoiceUpdatedV1(context.Background(), fcState, nil); err != nil {
			t.Fatalf("Failed to insert block: %v", err)
		}
		if ethservice.BlockChain().CurrentBlock().Number.Uint64() != payload.ExecutionPayload.Number {
			t.Fatalf("Chain head should be updated")
		}
		parent = ethservice.BlockChain().CurrentBlock()
	}
}

// TestNewPayloadNilWithdrawal checks that a payload whose withdrawals list has a
// null entry is rejected with INVALID instead of panicking in block execution.
func TestNewPayloadNilWithdrawal(t *testing.T) {
	genesis, blocks := generateMergeChain(10, true)
	shanghai := blocks[len(blocks)-1].Time() + 5
	genesis.Config.ShanghaiTime = &shanghai
	genesis.Config.CancunTime = &shanghai
	genesis.Config.BlobScheduleConfig = params.DefaultBlobSchedule

	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()
	api := newConsensusAPIWithoutHeartbeat(ethservice)

	var (
		parent = ethservice.BlockChain().CurrentHeader()
		attrs  = &engine.PayloadAttributes{
			Timestamp:   parent.Time + 5,
			Withdrawals: make([]*types.Withdrawal, 0),
			BeaconRoot:  &common.Hash{42},
		}
		fcState = engine.ForkchoiceStateV1{HeadBlockHash: parent.Hash()}
	)
	if _, err := api.ForkchoiceUpdatedV3(context.Background(), fcState, attrs); err != nil {
		t.Fatalf("failed to prepare payload: %v", err)
	}
	payloadID := (&miner.BuildPayloadArgs{
		Parent:       fcState.HeadBlockHash,
		Timestamp:    attrs.Timestamp,
		FeeRecipient: attrs.SuggestedFeeRecipient,
		Random:       attrs.Random,
		Withdrawals:  attrs.Withdrawals,
		BeaconRoot:   attrs.BeaconRoot,
		Version:      engine.PayloadV3,
	}).Id()
	envelope, err := api.GetPayloadV3(payloadID)
	if err != nil {
		t.Fatalf("failed to get payload: %v", err)
	}
	block, err := engine.ExecutableDataToBlock(*envelope.ExecutionPayload, []common.Hash{}, attrs.BeaconRoot, nil)
	if err != nil {
		t.Fatalf("failed to convert payload: %v", err)
	}
	// Rebuild the block with a null withdrawal entry and update the payload's
	// block hash, so the hash matches what executing the tampered block would
	// produce and only the withdrawal entry itself is invalid.
	withdrawals := []*types.Withdrawal{nil}
	tampered := types.NewBlockFromBody(block.Header(), types.Body{
		Transactions: block.Transactions(),
		Withdrawals:  withdrawals,
	}, trie.NewStackTrie(nil))

	data := *envelope.ExecutionPayload
	data.Withdrawals = withdrawals
	data.BlockHash = tampered.Hash()

	status, err := api.NewPayloadV3(context.Background(), data, []common.Hash{}, attrs.BeaconRoot)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.Status != engine.INVALID {
		t.Fatalf("unexpected status %q, want %q", status.Status, engine.INVALID)
	}
	if status.ValidationError == nil || !strings.Contains(*status.ValidationError, "nil withdrawal") {
		t.Fatalf("unexpected validation error: %v", status.ValidationError)
	}
}

func assembleEnvelope(api *ConsensusAPI, parentHash common.Hash, params *engine.PayloadAttributes) (*engine.ExecutionPayloadEnvelope, error) {
	args := &miner.BuildPayloadArgs{
		Parent:       parentHash,
		Timestamp:    params.Timestamp,
		FeeRecipient: params.SuggestedFeeRecipient,
		Random:       params.Random,
		Withdrawals:  params.Withdrawals,
		BeaconRoot:   params.BeaconRoot,
	}
	payload, err := api.eth.Miner().BuildPayload(context.Background(), args, false)
	if err != nil {
		return nil, err
	}
	return payload.ResolveFull(), nil
}

func assembleBlock(api *ConsensusAPI, parentHash common.Hash, params *engine.PayloadAttributes) (*engine.ExecutableData, error) {
	envelope, err := assembleEnvelope(api, parentHash, params)
	if err != nil {
		return nil, err
	}
	return envelope.ExecutionPayload, nil
}

func TestEmptyBlocks(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	commonAncestor := ethservice.BlockChain().CurrentBlock()
	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// Setup 10 blocks on the canonical chain
	setupBlocks(t, ethservice, 10, commonAncestor, func(parent *types.Header) {}, nil, nil)

	// (1) check LatestValidHash by sending a normal payload (P1'')
	payload := getNewPayload(t, api, commonAncestor, nil, nil)

	status, err := api.NewPayloadV1(context.Background(), *payload)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != engine.VALID {
		t.Errorf("invalid status: expected VALID got: %v", status.Status)
	}
	if !bytes.Equal(status.LatestValidHash[:], payload.BlockHash[:]) {
		t.Fatalf("invalid LVH: got %v want %v", status.LatestValidHash, payload.BlockHash)
	}

	// (2) Now send P1' which is invalid
	payload = getNewPayload(t, api, commonAncestor, nil, nil)
	payload.GasUsed += 1
	payload = setBlockhash(payload)
	// Now latestValidHash should be the common ancestor
	status, err = api.NewPayloadV1(context.Background(), *payload)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != engine.INVALID {
		t.Errorf("invalid status: expected INVALID got: %v", status.Status)
	}
	// Expect 0x0 on INVALID block on top of PoW block
	expected := common.Hash{}
	if !bytes.Equal(status.LatestValidHash[:], expected[:]) {
		t.Fatalf("invalid LVH: got %v want %v", status.LatestValidHash, expected)
	}

	// (3) Now send a payload with unknown parent
	payload = getNewPayload(t, api, commonAncestor, nil, nil)
	payload.ParentHash = common.Hash{1}
	payload = setBlockhash(payload)
	// Now latestValidHash should be the common ancestor
	status, err = api.NewPayloadV1(context.Background(), *payload)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != engine.SYNCING {
		t.Errorf("invalid status: expected SYNCING got: %v", status.Status)
	}
	if status.LatestValidHash != nil {
		t.Fatalf("invalid LVH: got %v wanted nil", status.LatestValidHash)
	}
}

func getNewEnvelope(t *testing.T, api *ConsensusAPI, parent *types.Header, withdrawals []*types.Withdrawal, beaconRoot *common.Hash) *engine.ExecutionPayloadEnvelope {
	params := engine.PayloadAttributes{
		Timestamp:             parent.Time + 1,
		Random:                crypto.Keccak256Hash([]byte{byte(1)}),
		SuggestedFeeRecipient: parent.Coinbase,
		Withdrawals:           withdrawals,
		BeaconRoot:            beaconRoot,
	}

	envelope, err := assembleEnvelope(api, parent.Hash(), &params)
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func getNewPayload(t *testing.T, api *ConsensusAPI, parent *types.Header, withdrawals []*types.Withdrawal, beaconRoot *common.Hash) *engine.ExecutableData {
	return getNewEnvelope(t, api, parent, withdrawals, beaconRoot).ExecutionPayload
}

// setBlockhash sets the blockhash of a modified ExecutableData.
// Can be used to make modified payloads look valid.
func setBlockhash(data *engine.ExecutableData) *engine.ExecutableData {
	txs, _ := decodeTransactions(data.Transactions)
	number := big.NewInt(0)
	number.SetUint64(data.Number)
	header := &types.Header{
		ParentHash:  data.ParentHash,
		UncleHash:   types.EmptyUncleHash,
		Coinbase:    data.FeeRecipient,
		Root:        data.StateRoot,
		TxHash:      types.DeriveSha(types.Transactions(txs), trie.NewStackTrie(nil)),
		ReceiptHash: data.ReceiptsRoot,
		Bloom:       types.BytesToBloom(data.LogsBloom),
		Difficulty:  common.Big0,
		Number:      number,
		GasLimit:    data.GasLimit,
		GasUsed:     data.GasUsed,
		Time:        data.Timestamp,
		BaseFee:     data.BaseFeePerGas,
		Extra:       data.ExtraData,
		MixDigest:   data.Random,
	}
	block := types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: txs})
	data.BlockHash = block.Hash()
	return data
}

func decodeTransactions(enc [][]byte) ([]*types.Transaction, error) {
	var txs = make([]*types.Transaction, len(enc))
	for i, encTx := range enc {
		var tx types.Transaction
		if err := tx.UnmarshalBinary(encTx); err != nil {
			return nil, fmt.Errorf("invalid transaction %d: %v", i, err)
		}
		txs[i] = &tx
	}
	return txs, nil
}

func TestTrickRemoteBlockCache(t *testing.T) {
	// Setup two nodes
	genesis, preMergeBlocks := generateMergeChain(10, false)
	nodeA, ethserviceA := startEthService(t, genesis, preMergeBlocks)
	nodeB, ethserviceB := startEthService(t, genesis, preMergeBlocks)
	defer nodeA.Close()
	defer nodeB.Close()
	for nodeB.Server().NodeInfo().Ports.Listener == 0 {
		time.Sleep(250 * time.Millisecond)
	}
	nodeA.Server().AddPeer(nodeB.Server().Self())
	nodeB.Server().AddPeer(nodeA.Server().Self())
	apiA := newConsensusAPIWithoutHeartbeat(ethserviceA)
	apiB := newConsensusAPIWithoutHeartbeat(ethserviceB)

	commonAncestor := ethserviceA.BlockChain().CurrentBlock()

	// Setup 10 blocks on the canonical chain
	setupBlocks(t, ethserviceA, 10, commonAncestor, func(parent *types.Header) {}, nil, nil)
	commonAncestor = ethserviceA.BlockChain().CurrentBlock()

	var invalidChain []*engine.ExecutableData
	// create a valid payload (P1)
	//payload1 := getNewPayload(t, apiA, commonAncestor)
	//invalidChain = append(invalidChain, payload1)

	// create an invalid payload2 (P2)
	payload2 := getNewPayload(t, apiA, commonAncestor, nil, nil)
	//payload2.ParentHash = payload1.BlockHash
	payload2.GasUsed += 1
	payload2 = setBlockhash(payload2)
	invalidChain = append(invalidChain, payload2)

	head := payload2
	// create some valid payloads on top
	for i := 0; i < 10; i++ {
		payload := getNewPayload(t, apiA, commonAncestor, nil, nil)
		payload.ParentHash = head.BlockHash
		payload = setBlockhash(payload)
		invalidChain = append(invalidChain, payload)
		head = payload
	}

	// feed the payloads to node B
	for _, payload := range invalidChain {
		status, err := apiB.NewPayloadV1(context.Background(), *payload)
		if err != nil {
			panic(err)
		}
		if status.Status == engine.VALID {
			t.Error("invalid status: VALID on an invalid chain")
		}
		// Now reorg to the head of the invalid chain
		resp, err := apiB.ForkchoiceUpdatedV1(context.Background(), engine.ForkchoiceStateV1{HeadBlockHash: payload.BlockHash, SafeBlockHash: payload.BlockHash, FinalizedBlockHash: payload.ParentHash}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.PayloadStatus.Status == engine.VALID {
			t.Error("invalid status: VALID on an invalid chain")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestInvalidBloom(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	commonAncestor := ethservice.BlockChain().CurrentBlock()
	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// Setup 10 blocks on the canonical chain
	setupBlocks(t, ethservice, 10, commonAncestor, func(parent *types.Header) {}, nil, nil)

	// (1) check LatestValidHash by sending a normal payload (P1'')
	payload := getNewPayload(t, api, commonAncestor, nil, nil)
	payload.LogsBloom = append(payload.LogsBloom, byte(1))
	status, err := api.NewPayloadV1(context.Background(), *payload)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != engine.INVALID {
		t.Errorf("invalid status: expected INVALID got: %v", status.Status)
	}
}

// TestSimultaneousNewBlock does several parallel inserts, both as
// newPayLoad and forkchoiceUpdate. This is to test that the api behaves
// well even of the caller is not being 'serial'.
func TestSimultaneousNewBlock(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	var (
		api    = newConsensusAPIWithoutHeartbeat(ethservice)
		parent = preMergeBlocks[len(preMergeBlocks)-1]
	)
	for i := 0; i < 10; i++ {
		execData, err := assembleBlock(api, parent.Hash(), &engine.PayloadAttributes{
			Timestamp: parent.Time() + 5,
		})
		if err != nil {
			t.Fatalf("Failed to create the executable data %v", err)
		}
		// Insert it 10 times in parallel. Should be ignored.
		{
			var (
				wg      sync.WaitGroup
				testErr error
				errMu   sync.Mutex
			)
			wg.Add(10)
			for ii := 0; ii < 10; ii++ {
				go func() {
					defer wg.Done()
					if newResp, err := api.NewPayloadV1(context.Background(), *execData); err != nil {
						errMu.Lock()
						testErr = fmt.Errorf("failed to insert block: %w", err)
						errMu.Unlock()
					} else if newResp.Status != "VALID" {
						errMu.Lock()
						testErr = fmt.Errorf("failed to insert block: %v", newResp.Status)
						errMu.Unlock()
					}
				}()
			}
			wg.Wait()
			if testErr != nil {
				t.Fatal(testErr)
			}
		}
		block, err := engine.ExecutableDataToBlock(*execData, nil, nil, nil)
		if err != nil {
			t.Fatalf("Failed to convert executable data to block %v", err)
		}
		if ethservice.BlockChain().CurrentBlock().Number.Uint64() != block.NumberU64()-1 {
			t.Fatalf("Chain head shouldn't be updated")
		}
		fcState := engine.ForkchoiceStateV1{
			HeadBlockHash:      block.Hash(),
			SafeBlockHash:      block.Hash(),
			FinalizedBlockHash: block.Hash(),
		}
		{
			var (
				wg      sync.WaitGroup
				testErr error
				errMu   sync.Mutex
			)
			wg.Add(10)
			// Do each FCU 10 times
			for ii := 0; ii < 10; ii++ {
				go func() {
					defer wg.Done()
					if _, err := api.ForkchoiceUpdatedV1(context.Background(), fcState, nil); err != nil {
						errMu.Lock()
						testErr = fmt.Errorf("failed to insert block: %w", err)
						errMu.Unlock()
					}
				}()
			}
			wg.Wait()
			if testErr != nil {
				t.Fatal(testErr)
			}
		}
		if have, want := ethservice.BlockChain().CurrentBlock().Number.Uint64(), block.NumberU64(); have != want {
			t.Fatalf("Chain head should be updated, have %d want %d", have, want)
		}
		parent = block
	}
}

// TestWithdrawals creates and verifies two post-Shanghai blocks. The first
// includes zero withdrawals and the second includes two.
func TestWithdrawals(t *testing.T) {
	genesis, blocks := generateMergeChain(10, true)
	// Set shanghai time to last block + 5 seconds (first post-merge block)
	time := blocks[len(blocks)-1].Time() + 5
	genesis.Config.ShanghaiTime = &time

	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// 10: Build Shanghai block with no withdrawals.
	parent := ethservice.BlockChain().CurrentHeader()
	blockParams := engine.PayloadAttributes{
		Timestamp:   parent.Time + 5,
		Withdrawals: make([]*types.Withdrawal, 0),
	}
	fcState := engine.ForkchoiceStateV1{
		HeadBlockHash: parent.Hash(),
	}
	resp, err := api.ForkchoiceUpdatedV2(context.Background(), fcState, &blockParams)
	if err != nil {
		t.Fatalf("error preparing payload, err=%v", err)
	}
	if resp.PayloadStatus.Status != engine.VALID {
		t.Fatalf("unexpected status (got: %s, want: %s)", resp.PayloadStatus.Status, engine.VALID)
	}

	// 10: verify state root is the same as parent
	payloadID := (&miner.BuildPayloadArgs{
		Parent:       fcState.HeadBlockHash,
		Timestamp:    blockParams.Timestamp,
		FeeRecipient: blockParams.SuggestedFeeRecipient,
		Random:       blockParams.Random,
		Withdrawals:  blockParams.Withdrawals,
		BeaconRoot:   blockParams.BeaconRoot,
		Version:      engine.PayloadV2,
	}).Id()
	execData, err := api.GetPayloadV2(payloadID)
	if err != nil {
		t.Fatalf("error getting payload, err=%v", err)
	}
	if execData.ExecutionPayload.StateRoot != parent.Root {
		t.Fatalf("mismatch state roots (got: %s, want: %s)", execData.ExecutionPayload.StateRoot, blocks[8].Root())
	}

	// 10: verify locally built block
	if status, err := api.NewPayloadV2(context.Background(), *execData.ExecutionPayload); err != nil {
		t.Fatalf("error validating payload: %v", err)
	} else if status.Status != engine.VALID {
		t.Fatalf("invalid payload")
	}

	// 11: build shanghai block with withdrawal
	aa := common.Address{0xaa}
	bb := common.Address{0xbb}
	blockParams = engine.PayloadAttributes{
		Timestamp: execData.ExecutionPayload.Timestamp + 5,
		Withdrawals: []*types.Withdrawal{
			{
				Index:   0,
				Address: aa,
				Amount:  32,
			},
			{
				Index:   1,
				Address: bb,
				Amount:  33,
			},
		},
	}
	fcState.HeadBlockHash = execData.ExecutionPayload.BlockHash
	_, err = api.ForkchoiceUpdatedV2(context.Background(), fcState, &blockParams)
	if err != nil {
		t.Fatalf("error preparing payload, err=%v", err)
	}

	// 11: verify locally build block.
	payloadID = (&miner.BuildPayloadArgs{
		Parent:       fcState.HeadBlockHash,
		Timestamp:    blockParams.Timestamp,
		FeeRecipient: blockParams.SuggestedFeeRecipient,
		Random:       blockParams.Random,
		Withdrawals:  blockParams.Withdrawals,
		BeaconRoot:   blockParams.BeaconRoot,
		Version:      engine.PayloadV2,
	}).Id()
	execData, err = api.GetPayloadV2(payloadID)
	if err != nil {
		t.Fatalf("error getting payload, err=%v", err)
	}
	if status, err := api.NewPayloadV2(context.Background(), *execData.ExecutionPayload); err != nil {
		t.Fatalf("error validating payload: %v", err)
	} else if status.Status != engine.VALID {
		t.Fatalf("invalid payload")
	}

	// 11: set block as head.
	fcState.HeadBlockHash = execData.ExecutionPayload.BlockHash
	_, err = api.ForkchoiceUpdatedV2(context.Background(), fcState, nil)
	if err != nil {
		t.Fatalf("error preparing payload, err=%v", err)
	}

	// 11: verify withdrawals were processed.
	db, _, err := ethservice.APIBackend.StateAndHeaderByNumber(context.Background(), rpc.BlockNumber(execData.ExecutionPayload.Number))
	if err != nil {
		t.Fatalf("unable to load db: %v", err)
	}
	for i, w := range blockParams.Withdrawals {
		// w.Amount is in gwei, balance in wei
		if db.GetBalance(w.Address).Uint64() != w.Amount*params.GWei {
			t.Fatalf("failed to process withdrawal %d", i)
		}
	}
}

func TestNilWithdrawals(t *testing.T) {
	genesis, blocks := generateMergeChain(10, true)
	// Set shanghai time to last block + 4 seconds (first post-merge block)
	time := blocks[len(blocks)-1].Time() + 4
	genesis.Config.ShanghaiTime = &time

	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)
	parent := ethservice.BlockChain().CurrentHeader()
	aa := common.Address{0xaa}

	type test struct {
		blockParams engine.PayloadAttributes
		wantErr     bool
	}
	tests := []test{
		// Before Shanghai
		{
			blockParams: engine.PayloadAttributes{
				Timestamp:   parent.Time + 2,
				Withdrawals: nil,
			},
			wantErr: false,
		},
		{
			blockParams: engine.PayloadAttributes{
				Timestamp:   parent.Time + 2,
				Withdrawals: make([]*types.Withdrawal, 0),
			},
			wantErr: true,
		},
		{
			blockParams: engine.PayloadAttributes{
				Timestamp: parent.Time + 2,
				Withdrawals: []*types.Withdrawal{
					{
						Index:   0,
						Address: aa,
						Amount:  32,
					},
				},
			},
			wantErr: true,
		},
		// After Shanghai
		{
			blockParams: engine.PayloadAttributes{
				Timestamp:   parent.Time + 5,
				Withdrawals: nil,
			},
			wantErr: true,
		},
		{
			blockParams: engine.PayloadAttributes{
				Timestamp:   parent.Time + 5,
				Withdrawals: make([]*types.Withdrawal, 0),
			},
			wantErr: false,
		},
		{
			blockParams: engine.PayloadAttributes{
				Timestamp: parent.Time + 5,
				Withdrawals: []*types.Withdrawal{
					{
						Index:   0,
						Address: aa,
						Amount:  32,
					},
				},
			},
			wantErr: false,
		},
	}

	fcState := engine.ForkchoiceStateV1{
		HeadBlockHash: parent.Hash(),
	}

	for _, test := range tests {
		var (
			err            error
			payloadVersion engine.PayloadVersion
			shanghai       = genesis.Config.IsShanghai(genesis.Config.LondonBlock, test.blockParams.Timestamp)
		)
		if !shanghai {
			payloadVersion = engine.PayloadV1
			_, err = api.ForkchoiceUpdatedV1(context.Background(), fcState, &test.blockParams)
		} else {
			payloadVersion = engine.PayloadV2
			_, err = api.ForkchoiceUpdatedV2(context.Background(), fcState, &test.blockParams)
		}
		if test.wantErr {
			if err == nil {
				t.Fatal("wanted error on fcuv2 with invalid withdrawals")
			}
			continue
		}
		if err != nil {
			t.Fatalf("error preparing payload, err=%v", err)
		}

		// 11: verify locally build block.
		payloadID := (&miner.BuildPayloadArgs{
			Parent:       fcState.HeadBlockHash,
			Timestamp:    test.blockParams.Timestamp,
			FeeRecipient: test.blockParams.SuggestedFeeRecipient,
			Random:       test.blockParams.Random,
			Version:      payloadVersion,
		}).Id()
		if !shanghai {
			if _, err := api.GetPayloadV2(payloadID); err != nil {
				t.Fatalf("GetPayloadV2 rejected pre-shanghai payload: %v", err)
			}
		}
		execData, err := api.getPayload(payloadID, false, nil, nil)
		if err != nil {
			t.Fatalf("error getting payload, err=%v", err)
		}
		var status engine.PayloadStatusV1
		if !shanghai {
			status, err = api.NewPayloadV1(context.Background(), *execData.ExecutionPayload)
		} else {
			status, err = api.NewPayloadV2(context.Background(), *execData.ExecutionPayload)
		}
		if err != nil {
			t.Fatalf("error validating payload: %v", err.(*engine.EngineAPIError).ErrorData())
		} else if status.Status != engine.VALID {
			t.Fatalf("invalid payload")
		}
	}
}

func setupBodies(t *testing.T) (*node.Node, *eth.Ethereum, []*types.Block) {
	genesis, blocks := generateMergeChain(10, true)

	// Enable next forks on the last block.
	time := blocks[len(blocks)-1].Header().Time + 1
	genesis.Config.ShanghaiTime = &time
	genesis.Config.CancunTime = &time
	genesis.Config.PragueTime = &time
	genesis.Config.BlobScheduleConfig = params.DefaultBlobSchedule

	n, ethservice := startEthService(t, genesis, blocks)

	var (
		// This EVM code generates a log when the contract is created.
		logCode = common.Hex2Bytes("60606040525b7f24ec1d3ff24c2f6ff210738839dbc339cd45a5294d85c79361016243157aae7b60405180905060405180910390a15b600a8060416000396000f360606040526008565b00")
		parent  = ethservice.BlockChain().CurrentBlock()
	)

	// Each block, this callback will include two txs that generate body values like logs and requests.
	callback := func(parent *types.Header) {
		var (
			statedb, _ = ethservice.BlockChain().StateAt(parent.Root, parent.Number, parent.Time)
			// Create tx to trigger log generator.
			tx1, _ = types.SignTx(types.NewContractCreation(statedb.GetNonce(testAddr), new(big.Int), 1000000, big.NewInt(2*params.InitialBaseFee), logCode), types.LatestSigner(ethservice.BlockChain().Config()), testKey)
			// Create tx to trigger deposit generator.
			tx2, _ = types.SignTx(types.NewTransaction(statedb.GetNonce(testAddr)+1, ethservice.APIBackend.ChainConfig().DepositContractAddress, new(big.Int), 500000, big.NewInt(2*params.InitialBaseFee), nil), types.LatestSigner(ethservice.BlockChain().Config()), testKey)
		)
		ethservice.TxPool().Add([]*types.Transaction{tx1}, false)
		ethservice.TxPool().Add([]*types.Transaction{tx2}, false)
	}

	// Make some withdrawals to include.
	withdrawals := make([][]*types.Withdrawal, 10)
	withdrawals[0] = nil // should be filtered out by miner
	withdrawals[1] = make([]*types.Withdrawal, 0)
	for i := 2; i < len(withdrawals); i++ {
		addr := make([]byte, 20)
		crand.Read(addr)
		withdrawals[i] = []*types.Withdrawal{
			{Index: rand.Uint64(), Validator: rand.Uint64(), Amount: rand.Uint64(), Address: common.BytesToAddress(addr)},
		}
	}

	// Make beacon root update for each block.
	beaconRoots := make([]common.Hash, 10)
	for i := 0; i < 10; i++ {
		beaconRoots[i] = common.Hash{byte(i)}
	}

	// Create the blocks.
	newHeaders := setupBlocks(t, ethservice, 10, parent, callback, withdrawals, beaconRoots)
	newBlocks := make([]*types.Block, len(newHeaders))
	for i, header := range newHeaders {
		newBlocks[i] = ethservice.BlockChain().GetBlock(header.Hash(), header.Number.Uint64())
	}

	return n, ethservice, append(blocks, newBlocks...)
}

func allHashes(blocks []*types.Block) []common.Hash {
	var hashes []common.Hash
	for _, b := range blocks {
		hashes = append(hashes, b.Hash())
	}
	return hashes
}
func allBodies(blocks []*types.Block) []*types.Body {
	var bodies []*types.Body
	for _, b := range blocks {
		bodies = append(bodies, b.Body())
	}
	return bodies
}

func TestGetBlockBodiesByHash(t *testing.T) {
	node, eth, blocks := setupBodies(t)
	api := newConsensusAPIWithoutHeartbeat(eth)
	defer node.Close()

	tests := []struct {
		results []*types.Body
		hashes  []common.Hash
	}{
		// First pow block
		{
			results: []*types.Body{eth.BlockChain().GetBlockByNumber(0).Body()},
			hashes:  []common.Hash{eth.BlockChain().GetBlockByNumber(0).Hash()},
		},
		// Last pow block
		{
			results: []*types.Body{blocks[9].Body()},
			hashes:  []common.Hash{blocks[9].Hash()},
		},
		// First post-merge block
		{
			results: []*types.Body{blocks[10].Body()},
			hashes:  []common.Hash{blocks[10].Hash()},
		},
		// Pre & post merge blocks
		{
			results: []*types.Body{blocks[0].Body(), blocks[9].Body(), blocks[14].Body()},
			hashes:  []common.Hash{blocks[0].Hash(), blocks[9].Hash(), blocks[14].Hash()},
		},
		// unavailable block
		{
			results: []*types.Body{blocks[0].Body(), nil, blocks[14].Body()},
			hashes:  []common.Hash{blocks[0].Hash(), {1, 2}, blocks[14].Hash()},
		},
		// same block multiple times
		{
			results: []*types.Body{blocks[0].Body(), nil, blocks[0].Body(), blocks[0].Body()},
			hashes:  []common.Hash{blocks[0].Hash(), {1, 2}, blocks[0].Hash(), blocks[0].Hash()},
		},
		// all blocks
		{
			results: allBodies(blocks),
			hashes:  allHashes(blocks),
		},
	}

	for k, test := range tests {
		result := api.GetPayloadBodiesByHashV2(test.hashes)
		for i, r := range result {
			if err := checkEqualBodyV2(test.results[i], r); err != nil {
				t.Fatalf("test %v: invalid response: %v\nexpected %+v\ngot %+v", k, err, test.results[i], r)
			}
		}
	}
}

func TestGetBlockBodiesByRange(t *testing.T) {
	node, eth, blocks := setupBodies(t)
	api := newConsensusAPIWithoutHeartbeat(eth)
	defer node.Close()

	tests := []struct {
		results []*types.Body
		start   hexutil.Uint64
		count   hexutil.Uint64
	}{
		{
			results: []*types.Body{blocks[9].Body()},
			start:   10,
			count:   1,
		},
		// Genesis
		{
			results: []*types.Body{blocks[0].Body()},
			start:   1,
			count:   1,
		},
		// First post-merge block
		{
			results: []*types.Body{blocks[9].Body()},
			start:   10,
			count:   1,
		},
		// Pre & post merge blocks
		{
			results: []*types.Body{blocks[7].Body(), blocks[8].Body(), blocks[9].Body(), blocks[10].Body()},
			start:   8,
			count:   4,
		},
		// unavailable block
		{
			results: []*types.Body{blocks[18].Body(), blocks[19].Body()},
			start:   19,
			count:   3,
		},
		// unavailable block
		{
			results: []*types.Body{blocks[19].Body()},
			start:   20,
			count:   2,
		},
		{
			results: []*types.Body{blocks[19].Body()},
			start:   20,
			count:   1,
		},
		// whole range unavailable
		{
			results: make([]*types.Body, 0),
			start:   22,
			count:   2,
		},
		// allBlocks
		{
			results: allBodies(blocks),
			start:   1,
			count:   hexutil.Uint64(len(blocks)),
		},
	}

	for k, test := range tests {
		result, err := api.GetPayloadBodiesByRangeV2(test.start, test.count)
		if err != nil {
			t.Fatal(err)
		}
		if len(result) == len(test.results) {
			for i, r := range result {
				if err := checkEqualBodyV2(test.results[i], r); err != nil {
					t.Fatalf("test %d: invalid response: %v\nexpected %+v\ngot %+v", k, err, test.results[i], r)
				}
			}
		} else {
			t.Fatalf("test %d: invalid length want %v got %v", k, len(test.results), len(result))
		}
	}
}

func TestGetBlockBodiesByRangeInvalidParams(t *testing.T) {
	node, eth, _ := setupBodies(t)
	api := newConsensusAPIWithoutHeartbeat(eth)
	defer node.Close()
	tests := []struct {
		start hexutil.Uint64
		count hexutil.Uint64
		want  *engine.EngineAPIError
	}{
		// Genesis
		{
			start: 0,
			count: 1,
			want:  engine.InvalidParams,
		},
		// No block requested
		{
			start: 1,
			count: 0,
			want:  engine.InvalidParams,
		},
		// Genesis & no block
		{
			start: 0,
			count: 0,
			want:  engine.InvalidParams,
		},
		// More than 1024 blocks
		{
			start: 1,
			count: 1025,
			want:  engine.TooLargeRequest,
		},
	}
	for i, tc := range tests {
		result, err := api.GetPayloadBodiesByRangeV2(tc.start, tc.count)
		if err == nil {
			t.Fatalf("test %d: expected error, got %v", i, result)
		}
		if have, want := err.Error(), tc.want.Error(); have != want {
			t.Fatalf("test %d: have %s, want %s", i, have, want)
		}
	}
}

func checkEqualBody(a *types.Body, b *engine.ExecutionPayloadBody) error {
	if a == nil && b == nil {
		return nil
	} else if a == nil || b == nil {
		return errors.New("nil vs. non-nil")
	}
	if len(a.Transactions) != len(b.TransactionData) {
		return errors.New("transactions length mismatch")
	}
	for i, tx := range a.Transactions {
		data, _ := tx.MarshalBinary()
		if !bytes.Equal(data, b.TransactionData[i]) {
			return fmt.Errorf("transaction %d mismatch", i)
		}
	}
	if !reflect.DeepEqual(a.Withdrawals, b.Withdrawals) {
		return errors.New("withdrawals mismatch")
	}
	return nil
}

func checkEqualBodyV2(a *types.Body, b *engine.ExecutionPayloadBodyV2) error {
	if b == nil {
		return checkEqualBody(a, nil)
	}
	return checkEqualBody(a, &b.ExecutionPayloadBody)
}

func TestGetPayloadBodyV2BlockAccessList(t *testing.T) {
	empty := bal.BlockAccessList{}
	emptyHash := empty.Hash()
	tests := []struct {
		name       string
		header     *types.Header
		accessList *bal.BlockAccessList
		want       string
	}{
		{
			name:       "retained empty BAL",
			header:     &types.Header{BlockAccessListHash: &emptyHash},
			accessList: &empty,
			want:       `"0xc0"`, // JSON-encoded hex string, quotes included
		},
		{
			name:   "pruned BAL",
			header: &types.Header{BlockAccessListHash: &emptyHash},
			want:   "null",
		},
		{
			name:   "pre-Amsterdam block",
			header: new(types.Header),
			want:   "null",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			block := types.NewBlockWithHeader(test.header).WithAccessListUnsafe(test.accessList)
			body := getBodyV2(block)
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			if got := string(fields["blockAccessList"]); got != test.want {
				t.Fatalf("unexpected blockAccessList: got %s, want %s", got, test.want)
			}
		})
	}
}

func TestGetPayloadBodyV1OmitsBlockAccessList(t *testing.T) {
	empty := bal.BlockAccessList{}
	emptyHash := empty.Hash()
	block := types.NewBlockWithHeader(&types.Header{BlockAccessListHash: &emptyHash}).WithAccessListUnsafe(&empty)
	encoded, err := json.Marshal(getBody(block))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["blockAccessList"]; ok {
		t.Fatal("V1 payload body contains blockAccessList")
	}
}

func TestBlockToPayloadWithBlobs(t *testing.T) {
	header := types.Header{}
	var txs []*types.Transaction

	inner := types.BlobTx{
		BlobHashes: make([]common.Hash, 1),
	}

	txs = append(txs, types.NewTx(&inner))
	sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion0, make([]kzg4844.Blob, 1), make([]kzg4844.Commitment, 1), make([]kzg4844.Proof, 1))
	sidecars := []*types.BlobTxSidecar{sidecar}

	block := types.NewBlock(&header, &types.Body{Transactions: txs}, nil, trie.NewStackTrie(nil))
	envelope := engine.BlockToExecutableData(block, nil, sidecars, nil)
	var want int
	for _, tx := range txs {
		want += len(tx.BlobHashes())
	}
	if got := len(envelope.BlobsBundle.Commitments); got != want {
		t.Fatalf("invalid number of commitments: got %v, want %v", got, want)
	}
	if got := len(envelope.BlobsBundle.Proofs); got != want {
		t.Fatalf("invalid number of proofs: got %v, want %v", got, want)
	}
	if got := len(envelope.BlobsBundle.Blobs); got != want {
		t.Fatalf("invalid number of blobs: got %v, want %v", got, want)
	}
	_, err := engine.ExecutableDataToBlock(*envelope.ExecutionPayload, make([]common.Hash, 1), nil, nil)
	if err != nil {
		t.Error(err)
	}
}

// This checks that beaconRoot is applied to the state from the engine API.
func TestParentBeaconBlockRoot(t *testing.T) {
	//log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(colorable.NewColorableStderr(), log.LevelTrace, true)))

	genesis, blocks := generateMergeChain(10, true)

	// Set cancun time to last block + 5 seconds
	time := blocks[len(blocks)-1].Time() + 5
	genesis.Config.ShanghaiTime = &time
	genesis.Config.CancunTime = &time
	genesis.Config.BlobScheduleConfig = params.DefaultBlobSchedule

	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// 11: Build Shanghai block with no withdrawals.
	parent := ethservice.BlockChain().CurrentHeader()
	blockParams := engine.PayloadAttributes{
		Timestamp:   parent.Time + 5,
		Withdrawals: make([]*types.Withdrawal, 0),
		BeaconRoot:  &common.Hash{42},
	}
	fcState := engine.ForkchoiceStateV1{
		HeadBlockHash: parent.Hash(),
	}
	resp, err := api.ForkchoiceUpdatedV3(context.Background(), fcState, &blockParams)
	if err != nil {
		t.Fatalf("error preparing payload, err=%v", err.(*engine.EngineAPIError).ErrorData())
	}
	if resp.PayloadStatus.Status != engine.VALID {
		t.Fatalf("unexpected status (got: %s, want: %s)", resp.PayloadStatus.Status, engine.VALID)
	}

	// 11: verify state root is the same as parent
	payloadID := (&miner.BuildPayloadArgs{
		Parent:       fcState.HeadBlockHash,
		Timestamp:    blockParams.Timestamp,
		FeeRecipient: blockParams.SuggestedFeeRecipient,
		Random:       blockParams.Random,
		Withdrawals:  blockParams.Withdrawals,
		BeaconRoot:   blockParams.BeaconRoot,
		Version:      engine.PayloadV3,
	}).Id()
	execData, err := api.GetPayloadV3(payloadID)
	if err != nil {
		t.Fatalf("error getting payload, err=%v", err)
	}

	// 11: verify locally built block
	if status, err := api.NewPayloadV3(context.Background(), *execData.ExecutionPayload, []common.Hash{}, &common.Hash{42}); err != nil {
		t.Fatalf("error validating payload: %v", err)
	} else if status.Status != engine.VALID {
		t.Fatalf("invalid payload")
	}

	fcState.HeadBlockHash = execData.ExecutionPayload.BlockHash
	resp, err = api.ForkchoiceUpdatedV3(context.Background(), fcState, nil)
	if err != nil {
		t.Fatalf("error preparing payload, err=%v", err.(*engine.EngineAPIError).ErrorData())
	}
	if resp.PayloadStatus.Status != engine.VALID {
		t.Fatalf("unexpected status (got: %s, want: %s)", resp.PayloadStatus.Status, engine.VALID)
	}

	// 11: verify beacon root was processed.
	db, _, err := ethservice.APIBackend.StateAndHeaderByNumber(context.Background(), rpc.BlockNumber(execData.ExecutionPayload.Number))
	if err != nil {
		t.Fatalf("unable to load db: %v", err)
	}
	var (
		timeIdx = common.BigToHash(big.NewInt(int64(execData.ExecutionPayload.Timestamp % 98304)))
		rootIdx = common.BigToHash(big.NewInt(int64((execData.ExecutionPayload.Timestamp % 98304) + 98304)))
	)

	if num := db.GetState(params.BeaconRootsAddress, timeIdx); num != timeIdx {
		t.Fatalf("incorrect number stored: want %s, got %s", timeIdx, num)
	}
	if root := db.GetState(params.BeaconRootsAddress, rootIdx); root != *blockParams.BeaconRoot {
		t.Fatalf("incorrect root stored: want %s, got %s", *blockParams.BeaconRoot, root)
	}
}

func TestWitnessCreationAndConsumption(t *testing.T) {
	//log.SetDefault(log.NewLogger(log.NewTerminalHandlerWithLevel(colorable.NewColorableStderr(), log.LevelTrace, true)))

	genesis, blocks := generateMergeChain(10, true)

	// Set cancun time to semi-last block + 5 seconds
	timestamp := blocks[len(blocks)-2].Time() + 5
	genesis.Config.ShanghaiTime = &timestamp
	genesis.Config.CancunTime = &timestamp
	genesis.Config.BlobScheduleConfig = params.DefaultBlobSchedule

	n, ethservice := startEthService(t, genesis, blocks[:9])
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)

	// Put the 10th block's tx in the pool and produce a new block
	txs := blocks[9].Transactions()

	ethservice.TxPool().Add(txs, true)
	blockParams := engine.PayloadAttributes{
		Timestamp:   blocks[8].Time() + 5,
		Withdrawals: make([]*types.Withdrawal, 0),
		BeaconRoot:  &common.Hash{42},
	}
	fcState := engine.ForkchoiceStateV1{
		HeadBlockHash:      blocks[8].Hash(),
		SafeBlockHash:      common.Hash{},
		FinalizedBlockHash: common.Hash{},
	}
	_, err := api.ForkchoiceUpdatedWithWitnessV3(context.Background(), fcState, &blockParams)
	if err != nil {
		t.Fatalf("error preparing payload, err=%v", err)
	}
	payloadID := (&miner.BuildPayloadArgs{
		Parent:       fcState.HeadBlockHash,
		Timestamp:    blockParams.Timestamp,
		FeeRecipient: blockParams.SuggestedFeeRecipient,
		Random:       blockParams.Random,
		Withdrawals:  blockParams.Withdrawals,
		BeaconRoot:   blockParams.BeaconRoot,
		Version:      engine.PayloadV3,
	}).Id()
	envelope, err := api.getPayload(payloadID, true, nil, nil)
	if err != nil {
		t.Fatalf("error getting payload, err=%v", err)
	}
	if len(envelope.ExecutionPayload.Transactions) != blocks[9].Transactions().Len() {
		t.Fatalf("invalid number of transactions %d != %d", len(envelope.ExecutionPayload.Transactions), blocks[9].Transactions().Len())
	}
	if envelope.Witness == nil {
		t.Fatalf("witness missing from payload")
	}
	// Test stateless execution of the created witness
	wantStateRoot := envelope.ExecutionPayload.StateRoot
	wantReceiptRoot := envelope.ExecutionPayload.ReceiptsRoot

	envelope.ExecutionPayload.StateRoot = common.Hash{}
	envelope.ExecutionPayload.ReceiptsRoot = common.Hash{}

	res, err := api.ExecuteStatelessPayloadV3(*envelope.ExecutionPayload, []common.Hash{}, &common.Hash{42}, *envelope.Witness)
	if err != nil {
		t.Fatalf("error executing stateless payload witness: %v", err)
	}
	if res.StateRoot != wantStateRoot {
		t.Fatalf("stateless state root mismatch: have %v, want %v", res.StateRoot, wantStateRoot)
	}
	if res.ReceiptsRoot != wantReceiptRoot {
		t.Fatalf("stateless receipt root mismatch: have %v, want %v", res.ReceiptsRoot, wantReceiptRoot)
	}
	// Test block insertion with witness creation
	envelope.ExecutionPayload.StateRoot = wantStateRoot
	envelope.ExecutionPayload.ReceiptsRoot = wantReceiptRoot

	res2, err := api.NewPayloadWithWitnessV3(context.Background(), *envelope.ExecutionPayload, []common.Hash{}, &common.Hash{42})
	if err != nil {
		t.Fatalf("error executing stateless payload witness: %v", err)
	}
	if res2.Witness == nil {
		t.Fatalf("witness missing from payload")
	}
	// Test stateless execution of the created witness
	wantStateRoot = envelope.ExecutionPayload.StateRoot
	wantReceiptRoot = envelope.ExecutionPayload.ReceiptsRoot

	envelope.ExecutionPayload.StateRoot = common.Hash{}
	envelope.ExecutionPayload.ReceiptsRoot = common.Hash{}

	res, err = api.ExecuteStatelessPayloadV3(*envelope.ExecutionPayload, []common.Hash{}, &common.Hash{42}, *res2.Witness)
	if err != nil {
		t.Fatalf("error executing stateless payload witness: %v", err)
	}
	if res.StateRoot != wantStateRoot {
		t.Fatalf("stateless state root mismatch: have %v, want %v", res.StateRoot, wantStateRoot)
	}
	if res.ReceiptsRoot != wantReceiptRoot {
		t.Fatalf("stateless receipt root mismatch: have %v, want %v", res.ReceiptsRoot, wantReceiptRoot)
	}
}

// TestGetClientVersion verifies the expected version info is returned.
func TestGetClientVersion(t *testing.T) {
	genesis, preMergeBlocks := generateMergeChain(10, false)
	n, ethservice := startEthService(t, genesis, preMergeBlocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)
	info := engine.ClientVersionV1{
		Code:    "TT",
		Name:    "test",
		Version: "1.1.1",
		Commit:  "0x12345678",
	}
	infos := api.GetClientVersionV1(info)
	if len(infos) != 1 {
		t.Fatalf("expected only one returned client version, got %d", len(infos))
	}
	info = infos[0]
	if info.Code != engine.ClientCode || info.Name != engine.ClientName || info.Version != version.WithMeta {
		t.Fatalf("client info does match expected, got %s", info.String())
	}
}

func TestValidateRequests(t *testing.T) {
	tests := []struct {
		name     string
		requests [][]byte
		wantErr  bool
	}{
		{
			name: "valid ascending",
			requests: [][]byte{
				{0x00, 0xAA, 0xBB}, // type 0x00
				{0x01, 0xCC},       // type 0x01
				{0x02, 0xDD},       // type 0x02
			},
			wantErr: false,
		},
		{
			name: "empty request (too short)",
			requests: [][]byte{
				{0x00}, // only 1 byte: type with no data
			},
			wantErr: true,
		},
		{
			name: "duplicate type",
			requests: [][]byte{
				{0x00, 0x11},
				{0x01, 0x22},
				{0x01, 0x33}, // duplicate type 0x01
			},
			wantErr: true,
		},
		{
			name: "out of order",
			requests: [][]byte{
				{0x01, 0xAA}, // type 0x01
				{0x00, 0xBB}, // type 0x00 out of order (should be ascending)
			},
			wantErr: true,
		},
		{
			name: "single request valid",
			requests: [][]byte{
				{0x01, 0xAB},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRequests(tt.requests)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateRequests(%v) error = %v, wantErr = %v",
					tt.requests, err, tt.wantErr)
			}
		})
	}
}

var (
	testBlobs          []*kzg4844.Blob
	testBlobCommits    []kzg4844.Commitment
	testBlobProofs     []kzg4844.Proof
	testBlobCellProofs [][]kzg4844.Proof
	testBlobVHashes    [][32]byte
)

func init() {
	for i := 0; i < 6; i++ {
		testBlob := &kzg4844.Blob{byte(i)}
		testBlobs = append(testBlobs, testBlob)

		testBlobCommit, _ := kzg4844.BlobToCommitment(testBlob)
		testBlobCommits = append(testBlobCommits, testBlobCommit)

		testBlobProof, _ := kzg4844.ComputeBlobProof(testBlob, testBlobCommit)
		testBlobProofs = append(testBlobProofs, testBlobProof)

		testBlobCellProof, _ := kzg4844.ComputeCellProofs(testBlob)
		testBlobCellProofs = append(testBlobCellProofs, testBlobCellProof)

		testBlobVHash := kzg4844.CalcBlobHashV1(sha256.New(), &testBlobCommit)
		testBlobVHashes = append(testBlobVHashes, testBlobVHash)
	}
}

// makeMultiBlobTx is a utility method to construct a random blob tx with
// certain number of blobs in its sidecar.
func makeMultiBlobTx(chainConfig *params.ChainConfig, nonce uint64, blobCount int, blobOffset int, key *ecdsa.PrivateKey, version byte, custody types.CustodyBitmap) *blobpool.BlobTxForPool {
	indices := custody.Indices()
	var (
		blobHashes  []common.Hash
		commitments []kzg4844.Commitment
		proofs      []kzg4844.Proof
		cells       []kzg4844.Cell
	)
	for i := 0; i < blobCount; i++ {
		j := blobOffset + i
		blobHashes = append(blobHashes, testBlobVHashes[j])
		commitments = append(commitments, testBlobCommits[j])
		if version == types.BlobSidecarVersion0 {
			proofs = append(proofs, testBlobProofs[j])
		} else {
			proofs = append(proofs, testBlobCellProofs[j]...)
		}
		full, _ := kzg4844.ComputeCells([]kzg4844.Blob{*testBlobs[j]})
		for _, idx := range indices {
			cells = append(cells, full[idx])
		}
	}
	blobtx := &types.BlobTx{
		ChainID:    uint256.MustFromBig(chainConfig.ChainID),
		Nonce:      nonce,
		GasTipCap:  uint256.NewInt(1),
		GasFeeCap:  uint256.NewInt(1000),
		Gas:        21000,
		BlobFeeCap: uint256.NewInt(1000),
		BlobHashes: blobHashes,
		Value:      uint256.NewInt(100),
	}
	return &blobpool.BlobTxForPool{
		Tx: types.MustSignNewTx(key, types.LatestSigner(chainConfig), blobtx),
		CellSidecar: &types.BlobTxCellSidecar{
			Version:     version,
			Cells:       cells,
			Commitments: commitments,
			Proofs:      proofs,
			Custody:     custody,
		},
	}
}

func newGetBlobEnv(t testing.TB, version byte, custody types.CustodyBitmap) (*node.Node, *ConsensusAPI) {
	var (
		// Create a database pre-initialize with a genesis block
		config = *params.MergedTestChainConfig

		key1, _ = crypto.GenerateKey()
		key2, _ = crypto.GenerateKey()
		key3, _ = crypto.GenerateKey()

		addr1 = crypto.PubkeyToAddress(key1.PublicKey)
		addr2 = crypto.PubkeyToAddress(key2.PublicKey)
		addr3 = crypto.PubkeyToAddress(key3.PublicKey)
	)
	// Disable Osaka fork for GetBlobsV1
	if version == 0 {
		config.OsakaTime = nil
	}
	gspec := &core.Genesis{
		Config: &config,
		Alloc: types.GenesisAlloc{
			testAddr: {Balance: testBalance},
			addr1:    {Balance: testBalance},
			addr2:    {Balance: testBalance},
			addr3:    {Balance: testBalance},
		},
		Difficulty: common.Big0,
	}
	n, ethServ := startEthService(t, gspec, nil)

	// fill blob txs into the pool, each holding only the given custody cells
	txs := []*blobpool.BlobTxForPool{
		makeMultiBlobTx(&config, 0, 2, 0, key1, version, custody), // blob[0, 2)
		makeMultiBlobTx(&config, 0, 2, 2, key2, version, custody), // blob[2, 4)
		makeMultiBlobTx(&config, 0, 2, 4, key3, version, custody), // blob[4, 6)
	}
	for _, ptx := range txs {
		if err := ethServ.BlobTxPool().AddPooledTx(ptx); err != nil {
			t.Fatalf("failed to add blob tx: %v", err)
		}
	}

	api := newConsensusAPIWithoutHeartbeat(ethServ)
	return n, api
}
func TestGetBlobsV2And3(t *testing.T) {
	n, api := newGetBlobEnv(t, 1, types.CustodyBitmapAll)
	defer n.Close()

	suites := []struct {
		start      int
		limit      int
		fillRandom bool
	}{
		{
			start: 0, limit: 1,
		},
		{
			start: 0, limit: 2,
		},
		{
			start: 1, limit: 3,
		},
		{
			start: 0, limit: 6,
		},
		{
			start: 1, limit: 5,
		},
		{
			start: 0, limit: 6, fillRandom: true,
		},
	}
	for i, suite := range suites {
		runGetBlobs(t, api.GetBlobsV2, suite.start, suite.limit, suite.fillRandom, false, fmt.Sprintf("GetBlobsV2 suite=%d", i))
		runGetBlobs(t, api.GetBlobsV3, suite.start, suite.limit, suite.fillRandom, true, fmt.Sprintf("GetBlobsV3 suite=%d %v", i, suite))
	}
}

// Benchmark GetBlobsV2 internals
// Note that this is not an RPC-level benchmark, so JSON-RPC overhead is not included.
func BenchmarkGetBlobsV2(b *testing.B) {
	n, api := newGetBlobEnv(b, 1, types.CustodyBitmapAll)
	defer n.Close()

	// for blobs in [1, 2, 4, 6], print string and run benchmark
	for _, blobs := range []int{1, 2, 4, 6} {
		name := fmt.Sprintf("blobs=%d", blobs)
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				runGetBlobs(b, api.GetBlobsV2, 0, blobs, false, false, name)
			}
		})
	}
}

type getBlobsFn func(ctx context.Context, hashes []common.Hash) (engine.BlobAndProofListV2, error)

func runGetBlobs(t testing.TB, getBlobs getBlobsFn, start, limit int, fillRandom bool, expectPartialResponse bool, name string) {
	// Fill the request for retrieving blobs
	var (
		vhashes []common.Hash
		expect  engine.BlobAndProofListV2
	)
	for j := start; j < limit; j++ {
		vhashes = append(vhashes, testBlobVHashes[j])
		var cellProofs []hexutil.Bytes
		for _, proof := range testBlobCellProofs[j] {
			cellProofs = append(cellProofs, proof[:])
		}
		expect = append(expect, &engine.BlobAndProofV2{
			Blob:       testBlobs[j][:],
			CellProofs: cellProofs,
		})
	}
	// fill missing blob
	if fillRandom {
		vhashes = append(vhashes, testrand.Hash())
	}
	result, err := getBlobs(context.Background(), vhashes)
	if err != nil {
		t.Errorf("Unexpected error for case %s, %v", name, err)
	}
	if fillRandom {
		if expectPartialResponse {
			expect = append(expect, nil)
		} else {
			// Nil is expected if getBlobs can not return a partial response
			expect = nil
			enc, err := json.Marshal(result)
			if err != nil {
				t.Fatalf("Failed to encode result for case %s: %v", name, err)
			}
			if string(enc) != "null" {
				t.Fatalf("Unexpected JSON result for case %s: got %s, want null", name, enc)
			}
		}
	}
	if !reflect.DeepEqual(result, expect) {
		t.Fatalf("Unexpected result for case %s", name)
	}
}

func TestGetBlobsV4(t *testing.T) {
	// The pool holds only this set of custody cells.
	custody := types.NewCustodyBitmap([]uint64{0, 1, 2, 3, 4})
	n, api := newGetBlobEnv(t, 1, custody)
	defer n.Close()

	masks := []struct {
		name string
		mask types.CustodyBitmap
	}{
		{"missing", types.NewCustodyBitmap([]uint64{5})},
		{"overlap", types.NewCustodyBitmap([]uint64{0, 2, 5, 127})},
		{"aligned", custody},
	}
	suites := []struct {
		start       int
		limit       int
		missingBlob bool
	}{
		{start: 0, limit: 1},
		{start: 0, limit: 2},
		{start: 1, limit: 3},
		{start: 0, limit: 6},
		{start: 1, limit: 5},
		{start: 0, limit: 6, missingBlob: true},
	}
	for _, m := range masks {
		for i, suite := range suites {
			runGetBlobsV4(t, api, custody, m.mask, suite.start, suite.limit, suite.missingBlob, fmt.Sprintf("GetBlobsV4 mask=%s suite=%d", m.name, i))
		}
	}
}

func runGetBlobsV4(t testing.TB, api *ConsensusAPI, custody, mask types.CustodyBitmap, start, limit int, missingBlob bool, name string) {
	// Fill the request for retrieving cells and build the expected response.
	var (
		vhashes []common.Hash
		expect  []*engine.BlobCellsAndProofsV1
		indices = mask.Indices()
	)
	for j := start; j < limit; j++ {
		vhashes = append(vhashes, testBlobVHashes[j])

		cells, err := kzg4844.ComputeCells([]kzg4844.Blob{*testBlobs[j]})
		if err != nil {
			t.Fatalf("Failed to compute cells for case %s: %v", name, err)
		}
		blobCells := make([]*hexutil.Bytes, len(indices))
		blobProofs := make([]*hexutil.Bytes, len(indices))
		for i, idx := range indices {
			if !custody.IsSet(idx) {
				continue
			}
			cell := hexutil.Bytes(cells[idx][:])
			blobCells[i] = &cell
			proof := hexutil.Bytes(testBlobCellProofs[j][idx][:])
			blobProofs[i] = &proof
		}
		expect = append(expect, &engine.BlobCellsAndProofsV1{
			BlobCells: blobCells,
			Proofs:    blobProofs,
		})
	}
	// put random missing blob
	if missingBlob {
		vhashes = append(vhashes, testrand.Hash())
		expect = append(expect, nil)
	}
	result, err := api.GetBlobsV4(vhashes, mask)
	if err != nil {
		t.Errorf("Unexpected error for case %s, %v", name, err)
	}
	if !reflect.DeepEqual(result, expect) {
		t.Fatalf("Unexpected result for case %s", name)
	}
}

// TestForkchoiceUpdatedV4 tests the custody bitmap argument added in V4.
func TestForkchoiceUpdatedV4(t *testing.T) {
	n, api := newGetBlobEnv(t, 1, types.CustodyBitmapAll)
	defer n.Close()

	head := api.eth.BlockChain().CurrentHeader().Hash()
	fcState := engine.ForkchoiceStateV1{
		HeadBlockHash:      head,
		SafeBlockHash:      head,
		FinalizedBlockHash: head,
	}

	// Non nil custody bitmap case.
	custody := types.NewCustodyBitmap([]uint64{0, 1, 2, 127})
	resp, err := api.ForkchoiceUpdatedV4(context.Background(), fcState, nil, &custody)
	if err != nil {
		t.Fatalf("Unexpected error with custody bitmap: %v", err)
	}
	if resp.PayloadStatus.Status != engine.VALID {
		t.Fatalf("Unexpected status with custody bitmap: got %s, want %s", resp.PayloadStatus.Status, engine.VALID)
	}

	// Nil custody bitmap case.
	resp, err = api.ForkchoiceUpdatedV4(context.Background(), fcState, nil, nil)
	if err != nil {
		t.Fatalf("Unexpected error with nil custody bitmap: %v", err)
	}
	if resp.PayloadStatus.Status != engine.VALID {
		t.Fatalf("Unexpected status with nil custody bitmap: got %s, want %s", resp.PayloadStatus.Status, engine.VALID)
	}
}

// TestSyncFetchedHeadSuperseded tests that a head fetched in the background is not synced to
// once a forkchoice update has taken effect since it was requested.
func TestSyncFetchedHeadSuperseded(t *testing.T) {
	genesis, blocks := generateMergeChain(10, true)
	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)
	var synced []common.Hash
	api.startBeaconSync = func(head, finalized *types.Header) error {
		synced = append(synced, head.Hash())
		return nil
	}
	headA := &types.Header{Number: big.NewInt(100), Extra: []byte("a")}

	// an update took effect after A was requested: the fetched A is dropped
	req := &headFetch{head: headA.Hash(), epoch: api.fetchEpoch}
	api.fetchEpoch++
	api.syncFetchedHead(headA, req)
	if len(synced) != 0 {
		t.Fatalf("synced to a superseded head: %v", synced)
	}
	// nothing took effect since A was requested: synced
	req = &headFetch{head: headA.Hash(), epoch: api.fetchEpoch}
	api.syncFetchedHead(headA, req)
	if len(synced) != 1 || synced[0] != headA.Hash() {
		t.Fatalf("expected a sync to %x, got %v", headA.Hash(), synced)
	}
}

// TestForkchoiceHeadFetchQueue tests the background fetch of unknown forkchoice heads through
// forkchoice updates: the update returns while the fetch is in progress, a head requested
// meanwhile replaces the waiting one, a fetched head is synced to while the later updates only
// requested heads still being fetched, a head requested again during its fetch is fetched
// once, and a fetched head is dropped once an update to a known head has taken effect.
func TestForkchoiceHeadFetchQueue(t *testing.T) {
	genesis, blocks := generateMergeChain(10, true)
	n, ethservice := startEthService(t, genesis, blocks)
	defer n.Close()

	api := newConsensusAPIWithoutHeartbeat(ethservice)
	headers := make(map[common.Hash]*types.Header)
	newHead := func(name string) common.Hash {
		header := &types.Header{Number: big.NewInt(100), Extra: []byte(name)}
		headers[header.Hash()] = header
		return header.Hash()
	}
	var (
		headA, headB, headC, headD = newHead("a"), newHead("b"), newHead("c"), newHead("d")

		fetching = make(chan common.Hash, 4) // fetches started
		release  = make(chan struct{})       // lets the fetch in progress finish
		synced   = make(chan common.Hash, 4)
		done     = make(chan struct{}) // releases the hooks when the test ends
	)
	defer func() {
		// release the hooks and let the fetch worker stop before the node closes
		close(done)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			api.headFetchLock.Lock()
			busy := api.headFetching
			api.headFetchLock.Unlock()
			if !busy {
				return
			}
		}
	}()
	api.fetchHeader = func(hash common.Hash) (*types.Header, error) {
		select {
		case fetching <- hash:
		case <-done:
		}
		select {
		case <-release:
			return headers[hash], nil
		case <-done:
			return nil, errors.New("test ended")
		}
	}
	api.startBeaconSync = func(head, finalized *types.Header) error {
		select {
		case synced <- head.Hash():
		case <-done:
		}
		return nil
	}
	update := func(head common.Hash, want string) {
		t.Helper()
		result := make(chan error, 1)
		go func() {
			resp, err := api.ForkchoiceUpdatedV1(context.Background(), engine.ForkchoiceStateV1{HeadBlockHash: head}, nil)
			if err == nil && resp.PayloadStatus.Status != want {
				err = fmt.Errorf("status %s, want %s", resp.PayloadStatus.Status, want)
			}
			result <- err
		}()
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("forkchoice update to %x: %v", head, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("forkchoice update to %x blocked", head)
		}
	}
	expect := func(ch chan common.Hash, want common.Hash, what string) {
		t.Helper()
		select {
		case have := <-ch:
			if have != want {
				t.Fatalf("%s: have %x, want %x", what, have, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timeout waiting for %x", what, want)
		}
	}
	finish := func() { // lets the fetch in progress finish
		t.Helper()
		select {
		case release <- struct{}{}:
		case <-time.After(5 * time.Second):
			t.Fatal("no fetch in progress")
		}
	}
	idle := func() { // waits for the fetch worker to stop; no further fetch may start
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			api.headFetchLock.Lock()
			busy := api.headFetching
			api.headFetchLock.Unlock()
			if !busy {
				return
			}
			select {
			case hash := <-fetching:
				t.Fatalf("unexpected fetch of %x", hash)
			case <-deadline:
				t.Fatal("background fetch didn't finish")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	// A is fetched; B and C are requested meanwhile, and C replaces B. No update has taken
	// effect, so A is synced to once fetched (progress towards C), and C is fetched next.
	update(headA, engine.SYNCING)
	expect(fetching, headA, "fetch")
	update(headB, engine.SYNCING)
	update(headC, engine.SYNCING)
	finish()
	expect(synced, headA, "sync")
	expect(fetching, headC, "fetch")

	// C is requested again while it is being fetched: synced to, but not fetched again.
	update(headC, engine.SYNCING)
	finish()
	expect(synced, headC, "sync")
	idle()
	for len(synced) > 0 { // the repeated request, served from the fetched header
		if hash := <-synced; hash != headC {
			t.Fatalf("synced to %x, want only %x", hash, headC)
		}
	}

	// D is fetched, but an update to a known head takes effect meanwhile: D is dropped.
	update(headD, engine.SYNCING)
	expect(fetching, headD, "fetch")
	update(blocks[len(blocks)-1].Hash(), engine.VALID)
	finish()
	idle()
	select {
	case hash := <-synced:
		t.Fatalf("synced to %x after an update to a known head", hash)
	default:
	}
}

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

package tracers

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/internal/ethapi/override"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

var (
	errStateNotFound = errors.New("state not found")
	errBlockNotFound = errors.New("block not found")
)

type testBackend struct {
	chainConfig *params.ChainConfig
	engine      consensus.Engine
	chaindb     ethdb.Database
	chain       *core.BlockChain

	refHook func() // Hook is invoked when the requested state is referenced
	relHook func() // Hook is invoked when the requested state is released
}

// newTestBackend creates a new test backend. OBS: After test is done, teardown must be
// invoked in order to release associated resources.
func newTestBackend(t *testing.T, n int, gspec *core.Genesis, generator func(i int, b *core.BlockGen)) *testBackend {
	backend := &testBackend{
		chainConfig: gspec.Config,
		engine:      ethash.NewFaker(),
		chaindb:     rawdb.NewMemoryDatabase(),
	}
	// Generate blocks for testing
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, backend.engine, n, generator)

	// Import the canonical chain
	options := &core.BlockChainConfig{
		TrieCleanLimit: 256,
		TrieDirtyLimit: 256,
		TrieTimeLimit:  5 * time.Minute,
		SnapshotLimit:  0,
		ArchiveMode:    true, // Archive mode
	}
	chain, err := core.NewBlockChain(backend.chaindb, gspec, backend.engine, options)
	if err != nil {
		t.Fatalf("failed to create tester chain: %v", err)
	}
	if n, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("block %d: failed to insert into chain: %v", n, err)
	}
	backend.chain = chain
	return backend
}

func (b *testBackend) HeaderByHash(ctx context.Context, hash common.Hash) (*types.Header, error) {
	return b.chain.GetHeaderByHash(hash), nil
}

func (b *testBackend) HeaderByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Header, error) {
	if number == rpc.PendingBlockNumber || number == rpc.LatestBlockNumber {
		return b.chain.CurrentHeader(), nil
	}
	return b.chain.GetHeaderByNumber(uint64(number)), nil
}

func (b *testBackend) BlockByHash(ctx context.Context, hash common.Hash) (*types.Block, error) {
	return b.chain.GetBlockByHash(hash), nil
}

func (b *testBackend) BlockByNumber(ctx context.Context, number rpc.BlockNumber) (*types.Block, error) {
	if number == rpc.PendingBlockNumber || number == rpc.LatestBlockNumber {
		return b.chain.GetBlockByNumber(b.chain.CurrentBlock().Number.Uint64()), nil
	}
	return b.chain.GetBlockByNumber(uint64(number)), nil
}

func (b *testBackend) GetCanonicalTransaction(txHash common.Hash) (bool, *types.Transaction, common.Hash, uint64, uint64) {
	tx, hash, blockNumber, index := rawdb.ReadCanonicalTransaction(b.chaindb, txHash)
	return tx != nil, tx, hash, blockNumber, index
}

func (b *testBackend) TxIndexDone() bool {
	return true
}

func (b *testBackend) RPCGasCap() uint64 {
	return 25000000
}

func (b *testBackend) ChainConfig() *params.ChainConfig {
	return b.chainConfig
}

func (b *testBackend) Engine() consensus.Engine {
	return b.engine
}

func (b *testBackend) ChainDb() ethdb.Database {
	return b.chaindb
}

func (b *testBackend) CurrentHeader() *types.Header {
	return b.chain.CurrentHeader()
}

// teardown releases the associated resources.
func (b *testBackend) teardown() {
	b.chain.Stop()
}

func (b *testBackend) StateAtBlock(ctx context.Context, block *types.Block, base *state.StateDB, readOnly bool, preferDisk bool) (*state.StateDB, StateReleaseFunc, error) {
	statedb, err := b.chain.StateAt(block.Root(), block.Number(), block.Time())
	if err != nil {
		return nil, nil, errStateNotFound
	}
	if b.refHook != nil {
		b.refHook()
	}
	release := func() {
		if b.relHook != nil {
			b.relHook()
		}
	}
	return statedb, release, nil
}

func (b *testBackend) StateAtTransaction(ctx context.Context, block *types.Block, txIndex int) (*types.Transaction, vm.BlockContext, *state.StateDB, StateReleaseFunc, error) {
	parent := b.chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	if parent == nil {
		return nil, vm.BlockContext{}, nil, nil, errBlockNotFound
	}
	statedb, release, err := b.StateAtBlock(ctx, parent, nil, true, false)
	if err != nil {
		return nil, vm.BlockContext{}, nil, nil, errStateNotFound
	}
	if txIndex == 0 && len(block.Transactions()) == 0 {
		return nil, vm.BlockContext{}, statedb, release, nil
	}
	// Recompute transactions up to the target index.
	signer := types.MakeSigner(b.chainConfig, block.Number(), block.Time())
	context := core.NewEVMBlockContext(block.Header(), b.chain, nil)
	evm := vm.NewEVM(context, statedb, b.chainConfig, vm.Config{})
	for idx, tx := range block.Transactions() {
		if idx == txIndex {
			return tx, context, statedb, release, nil
		}
		msg, _ := core.TransactionToMessage(tx, signer, block.BaseFee())
		if _, err := core.ApplyMessage(evm, msg, nil); err != nil {
			return nil, vm.BlockContext{}, nil, nil, fmt.Errorf("transaction %#x failed: %v", tx.Hash(), err)
		}
		statedb.Finalise(evm.GetRules())
	}
	return nil, vm.BlockContext{}, nil, nil, fmt.Errorf("transaction index %d out of range for block %#x", txIndex, block.Hash())
}

type stateTracer struct {
	Balance map[common.Address]*hexutil.Big
	Nonce   map[common.Address]hexutil.Uint64
	Storage map[common.Address]map[common.Hash]common.Hash
}

type tracedOpcodeLog struct {
	Op      string            `json:"op"`
	GasCost *uint64           `json:"gasCost"`
	Error   string            `json:"error,omitempty"`
	Stack   []string          `json:"stack"`
	Refund  *uint64           `json:"refund,omitempty"`
	Storage map[string]string `json:"storage,omitempty"`
}

type tracedOpcodeResult struct {
	Failed      bool              `json:"failed"`
	ReturnValue string            `json:"returnValue"`
	StructLogs  []tracedOpcodeLog `json:"structLogs"`
}

func newStateTracer(ctx *Context, cfg json.RawMessage, chainCfg *params.ChainConfig) (*Tracer, error) {
	t := &stateTracer{
		Balance: make(map[common.Address]*hexutil.Big),
		Nonce:   make(map[common.Address]hexutil.Uint64),
		Storage: make(map[common.Address]map[common.Hash]common.Hash),
	}
	return &Tracer{
		GetResult: func() (json.RawMessage, error) {
			return json.Marshal(t)
		},
		Hooks: &tracing.Hooks{
			OnBalanceChange: func(addr common.Address, prev, new *big.Int, reason tracing.BalanceChangeReason) {
				t.Balance[addr] = (*hexutil.Big)(new)
			},
			OnNonceChange: func(addr common.Address, prev, new uint64) {
				t.Nonce[addr] = hexutil.Uint64(new)
			},
			OnStorageChange: func(addr common.Address, slot common.Hash, prev, new common.Hash) {
				if t.Storage[addr] == nil {
					t.Storage[addr] = make(map[common.Hash]common.Hash)
				}
				t.Storage[addr][slot] = new
			},
		},
	}, nil
}

func TestStateHooks(t *testing.T) {
	t.Parallel()

	// Initialize test accounts
	var (
		key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		from    = crypto.PubkeyToAddress(key.PublicKey)
		to      = common.HexToAddress("0x00000000000000000000000000000000deadbeef")
		genesis = &core.Genesis{
			Config: params.TestChainConfig,
			Alloc: types.GenesisAlloc{
				from: {Balance: big.NewInt(params.Ether)},
				to: {
					Code: []byte{
						byte(vm.PUSH1), 0x2a, // stack: [42]
						byte(vm.PUSH1), 0x0, // stack: [0, 42]
						byte(vm.SSTORE), // stack: []
						byte(vm.STOP),
					},
				},
			},
		}
		genBlocks = 2
		signer    = types.HomesteadSigner{}
		nonce     = uint64(0)
		backend   = newTestBackend(t, genBlocks, genesis, func(i int, b *core.BlockGen) {
			// Transfer from account[0] to account[1]
			//    value: 1000 wei
			//    fee:   0 wei
			tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
				Nonce:    nonce,
				To:       &to,
				Value:    big.NewInt(1000),
				Gas:      params.TxGas,
				GasPrice: b.BaseFee(),
				Data:     nil}),
				signer, key)
			b.AddTx(tx)
			nonce++
		})
	)
	defer backend.teardown()
	DefaultDirectory.Register("stateTracer", newStateTracer, false)
	api := NewAPI(backend)
	tracer := "stateTracer"
	res, err := api.TraceCall(context.Background(), ethapi.TransactionArgs{From: &from, To: &to, Value: (*hexutil.Big)(big.NewInt(1000))}, nil, &TraceCallConfig{TraceConfig: TraceConfig{Tracer: &tracer}})
	if err != nil {
		t.Fatalf("failed to trace call: %v", err)
	}
	expected := `{"Balance":{"0x00000000000000000000000000000000deadbeef":"0x3e8","0x71562b71999873db5b286df957af199ec94617f7":"0xde0975924ed6f90"},"Nonce":{"0x71562b71999873db5b286df957af199ec94617f7":"0x3"},"Storage":{"0x00000000000000000000000000000000deadbeef":{"0x0000000000000000000000000000000000000000000000000000000000000000":"0x000000000000000000000000000000000000000000000000000000000000002a"}}}`
	if expected != fmt.Sprintf("%s", res) {
		t.Fatalf("unexpected trace result: have %s want %s", res, expected)
	}
}

func TestTraceCall(t *testing.T) {
	t.Parallel()

	// Initialize test accounts
	accounts := newAccounts(3)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Balance: big.NewInt(params.Ether)},
			accounts[2].addr: {Balance: big.NewInt(params.Ether)},
		},
	}
	genBlocks := 10
	signer := types.HomesteadSigner{}
	nonce := uint64(0)
	backend := newTestBackend(t, genBlocks, genesis, func(i int, b *core.BlockGen) {
		// Transfer from account[0] to account[1]
		//    value: 1000 wei
		//    fee:   0 wei
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    nonce,
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
		nonce++

		if i == genBlocks-2 {
			// Transfer from account[0] to account[2]
			tx, _ = types.SignTx(types.NewTx(&types.LegacyTx{
				Nonce:    nonce,
				To:       &accounts[2].addr,
				Value:    big.NewInt(1000),
				Gas:      params.TxGas,
				GasPrice: b.BaseFee(),
				Data:     nil}),
				signer, accounts[0].key)
			b.AddTx(tx)
			nonce++

			// Transfer from account[0] to account[1] again
			tx, _ = types.SignTx(types.NewTx(&types.LegacyTx{
				Nonce:    nonce,
				To:       &accounts[1].addr,
				Value:    big.NewInt(1000),
				Gas:      params.TxGas,
				GasPrice: b.BaseFee(),
				Data:     nil}),
				signer, accounts[0].key)
			b.AddTx(tx)
			nonce++
		}
	})

	uintPtr := func(i int) *hexutil.Uint { x := hexutil.Uint(i); return &x }

	defer backend.teardown()
	api := NewAPI(backend)
	var testSuite = []struct {
		blockNumber rpc.BlockNumber
		call        ethapi.TransactionArgs
		config      *TraceCallConfig
		expectErr   error
		expect      string
	}{
		// Standard JSON trace upon the genesis, plain transfer.
		{
			blockNumber: rpc.BlockNumber(0),
			call: ethapi.TransactionArgs{
				From:  &accounts[0].addr,
				To:    &accounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config:    nil,
			expectErr: nil,
			expect:    `{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}`,
		},
		// Standard JSON trace upon the head, plain transfer.
		{
			blockNumber: rpc.BlockNumber(genBlocks),
			call: ethapi.TransactionArgs{
				From:  &accounts[0].addr,
				To:    &accounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config:    nil,
			expectErr: nil,
			expect:    `{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}`,
		},
		// Upon the last state, default to the post block's state
		{
			blockNumber: rpc.BlockNumber(genBlocks - 1),
			call: ethapi.TransactionArgs{
				From:  &accounts[2].addr,
				To:    &accounts[0].addr,
				Value: (*hexutil.Big)(new(big.Int).Add(big.NewInt(params.Ether), big.NewInt(100))),
			},
			config: nil,
			expect: `{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}`,
		},
		// Before the first transaction, should be failed
		{
			blockNumber: rpc.BlockNumber(genBlocks - 1),
			call: ethapi.TransactionArgs{
				From:  &accounts[2].addr,
				To:    &accounts[0].addr,
				Value: (*hexutil.Big)(new(big.Int).Add(big.NewInt(params.Ether), big.NewInt(100))),
			},
			config:    &TraceCallConfig{TxIndex: uintPtr(0)},
			expectErr: fmt.Errorf("tracing failed: insufficient funds for gas * price + value: address %s have 1000000000000000000 want 1000000000000000100", accounts[2].addr),
		},
		// Before the target transaction, should be failed
		{
			blockNumber: rpc.BlockNumber(genBlocks - 1),
			call: ethapi.TransactionArgs{
				From:  &accounts[2].addr,
				To:    &accounts[0].addr,
				Value: (*hexutil.Big)(new(big.Int).Add(big.NewInt(params.Ether), big.NewInt(100))),
			},
			config:    &TraceCallConfig{TxIndex: uintPtr(1)},
			expectErr: fmt.Errorf("tracing failed: insufficient funds for gas * price + value: address %s have 1000000000000000000 want 1000000000000000100", accounts[2].addr),
		},
		// After the target transaction, should be succeeded
		{
			blockNumber: rpc.BlockNumber(genBlocks - 1),
			call: ethapi.TransactionArgs{
				From:  &accounts[2].addr,
				To:    &accounts[0].addr,
				Value: (*hexutil.Big)(new(big.Int).Add(big.NewInt(params.Ether), big.NewInt(100))),
			},
			config:    &TraceCallConfig{TxIndex: uintPtr(2)},
			expectErr: nil,
			expect:    `{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}`,
		},
		// Standard JSON trace upon the non-existent block, error expects
		{
			blockNumber: rpc.BlockNumber(genBlocks + 1),
			call: ethapi.TransactionArgs{
				From:  &accounts[0].addr,
				To:    &accounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config:    nil,
			expectErr: fmt.Errorf("block #%d not found", genBlocks+1),
			//expect:    nil,
		},
		// Standard JSON trace upon the latest block
		{
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From:  &accounts[0].addr,
				To:    &accounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config:    nil,
			expectErr: nil,
			expect:    `{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}`,
		},
		// Tracing on 'pending' should fail:
		{
			blockNumber: rpc.PendingBlockNumber,
			call: ethapi.TransactionArgs{
				From:  &accounts[0].addr,
				To:    &accounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config:    nil,
			expectErr: errors.New("tracing on top of pending is not supported"),
		},
		{
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From:  &accounts[0].addr,
				Input: &hexutil.Bytes{0x43}, // blocknumber
			},
			config: &TraceCallConfig{
				BlockOverrides: &override.BlockOverrides{Number: (*hexutil.Big)(big.NewInt(0x1337))},
			},
			expectErr: nil,
			expect: ` {"gas":53018,"failed":false,"returnValue":"0x","structLogs":[
		{"pc":0,"op":"NUMBER","gas":24946984,"gasCost":2,"depth":1,"stack":[]},
		{"pc":1,"op":"STOP","gas":24946982,"gasCost":0,"depth":1,"stack":["0x1337"]}]}`,
		},
		// Tests issue #33014 where accessing nil block number override panics.
		{
			blockNumber: rpc.BlockNumber(0),
			call: ethapi.TransactionArgs{
				From:  &accounts[0].addr,
				To:    &accounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config: &TraceCallConfig{
				BlockOverrides: &override.BlockOverrides{},
			},
			expectErr: nil,
			expect:    `{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}`,
		},
	}
	for i, testspec := range testSuite {
		result, err := api.TraceCall(context.Background(), testspec.call, &rpc.BlockNumberOrHash{BlockNumber: &testspec.blockNumber}, testspec.config)
		if testspec.expectErr != nil {
			if err == nil {
				t.Errorf("test %d: expect error %v, got nothing", i, testspec.expectErr)
				continue
			}
			if !reflect.DeepEqual(err.Error(), testspec.expectErr.Error()) {
				t.Errorf("test %d: error mismatch, want '%v', got '%v'", i, testspec.expectErr, err)
			}
		} else {
			if err != nil {
				t.Errorf("test %d: expect no error, got %v", i, err)
				continue
			}
			var have *logger.ExecutionResult
			if err := json.Unmarshal(result.(json.RawMessage), &have); err != nil {
				t.Errorf("test %d: failed to unmarshal result %v", i, err)
			}
			var want *logger.ExecutionResult
			if err := json.Unmarshal([]byte(testspec.expect), &want); err != nil {
				t.Errorf("test %d: failed to unmarshal result %v", i, err)
			}
			if !reflect.DeepEqual(have, want) {
				t.Errorf("test %d: result mismatch, want %v, got %v", i, testspec.expect, string(result.(json.RawMessage)))
			}
		}
	}
}

// TestTraceCallExecutionGasCapAmsterdam checks that after Amsterdam (EIP-8037),
// debug_traceCall may spend more than params.MaxTxGas on execution, as eth_call.
func TestTraceCallExecutionGasCapAmsterdam(t *testing.T) {
	t.Parallel()

	var (
		accounts = newAccounts(1)
		contract = common.HexToAddress("0x000000000000000000000000000000000000c0de")
		config   = *params.MergedTestChainConfig
		genesis  = &core.Genesis{
			Config:     &config,
			Difficulty: common.Big0,
			GasLimit:   60_000_000,
			Alloc: types.GenesisAlloc{
				accounts[0].addr: {Balance: big.NewInt(params.Ether)},
				// Returns the gas left at entry if it is at least 20M, reverts otherwise:
				//   GAS PUSH4 20000000 DUP2 LT PUSH1 0x11 JUMPI
				//   PUSH0 MSTORE PUSH1 0x20 PUSH0 RETURN
				//   JUMPDEST PUSH0 PUSH0 REVERT
				contract: {Code: common.FromHex("0x5a6301312d0081106011575f5260205ff35b5f5ffd")},
			},
		}
	)
	config.AmsterdamTime = new(uint64)
	backend := newTestBackend(t, 0, genesis, nil)
	defer backend.teardown()
	api := NewAPI(backend)

	gas := hexutil.Uint64(backend.RPCGasCap())
	latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	result, err := api.TraceCall(context.Background(), ethapi.TransactionArgs{From: &accounts[0].addr, To: &contract, Gas: &gas}, &latest, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var have struct {
		Failed bool `json:"failed"`
	}
	if err := json.Unmarshal(result.(json.RawMessage), &have); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}
	if have.Failed {
		t.Fatalf("execution failed, want execution gas above params.MaxTxGas: %s", result)
	}
}

// TestTraceCallForkOpNames checks that the struct logger names opcodes from the
// opcode set of the block's fork.
func TestTraceCallForkOpNames(t *testing.T) {
	t.Parallel()

	var (
		accounts = newAccounts(1)
		contract = common.HexToAddress("0x000000000000000000000000000000000000c0de")
		code     = []byte{byte(vm.DIFFICULTY), byte(vm.POP), byte(vm.PUSH0)}
	)
	for _, tc := range []struct {
		name       string
		config     *params.ChainConfig
		difficulty *big.Int
		want       []tracedOpcodeLog
	}{
		{
			name:   "london",
			config: params.TestChainConfig,
			want: []tracedOpcodeLog{
				{Op: "DIFFICULTY"},
				{Op: "POP"},
				{Op: "opcode 0x5f not defined", Error: "invalid opcode: PUSH0"},
			},
		},
		{
			name:       "osaka",
			config:     params.MergedTestChainConfig,
			difficulty: common.Big0,
			want:       []tracedOpcodeLog{{Op: "PREVRANDAO"}, {Op: "POP"}, {Op: "PUSH0"}, {Op: "STOP"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			genesis := &core.Genesis{
				Config:     tc.config,
				Difficulty: tc.difficulty,
				Alloc: types.GenesisAlloc{
					accounts[0].addr: {Balance: big.NewInt(params.Ether)},
					contract:         {Code: code},
				},
			}
			backend := newTestBackend(t, 0, genesis, nil)
			defer backend.teardown()

			latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
			result, err := NewAPI(backend).TraceCall(context.Background(), ethapi.TransactionArgs{From: &accounts[0].addr, To: &contract}, &latest, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var have tracedOpcodeResult
			if err := json.Unmarshal(result.(json.RawMessage), &have); err != nil {
				t.Fatalf("failed to unmarshal result: %v", err)
			}
			if len(have.StructLogs) != len(tc.want) {
				t.Fatalf("have %d steps, want %d: %s", len(have.StructLogs), len(tc.want), result)
			}
			for i, want := range tc.want {
				if have.StructLogs[i].Op != want.Op || have.StructLogs[i].Error != want.Error {
					t.Errorf("step %d: have op %q error %q, want op %q error %q", i, have.StructLogs[i].Op, have.StructLogs[i].Error, want.Op, want.Error)
				}
			}
		})
	}
}

// TestTraceCallAuthorizationsWithGasPrice checks that a call with gasPrice and
// an authorization list reaches the tracer with its authorizations, so the
// tracer can read the authorities before the authorizations are applied.
// Not parallel: it registers a tracer in DefaultDirectory.
func TestTraceCallAuthorizationsWithGasPrice(t *testing.T) {
	var (
		accounts  = newAccounts(2)
		authority = accounts[1].addr
		target    = common.HexToAddress("0x000000000000000000000000000000000000c0de")
		genesis   = &core.Genesis{
			Config:     params.MergedTestChainConfig,
			Difficulty: common.Big0,
			Alloc: types.GenesisAlloc{
				accounts[0].addr: {Balance: big.NewInt(params.Ether)},
				authority:        {Nonce: 5},
			},
		}
	)
	backend := newTestBackend(t, 0, genesis, nil)
	defer backend.teardown()

	// The tracer records the nonce of each authority at the start of the transaction.
	DefaultDirectory.Register("authorityTracer", func(ctx *Context, cfg json.RawMessage, chainCfg *params.ChainConfig) (*Tracer, error) {
		nonces := make(map[common.Address]hexutil.Uint64)
		return &Tracer{
			GetResult: func() (json.RawMessage, error) {
				return json.Marshal(nonces)
			},
			Hooks: &tracing.Hooks{
				OnTxStart: func(env *tracing.VMContext, tx *types.Transaction, from common.Address) {
					for _, auth := range tx.SetCodeAuthorizations() {
						if addr, err := auth.Authority(); err == nil {
							nonces[addr] = hexutil.Uint64(env.StateDB.GetNonce(addr))
						}
					}
				},
			},
		}, nil
	}, false)

	auth, err := types.SignSetCode(accounts[1].key, types.SetCodeAuthorization{Address: target, Nonce: 5})
	if err != nil {
		t.Fatal(err)
	}
	var (
		price  = (*hexutil.Big)(big.NewInt(2 * params.GWei))
		tracer = "authorityTracer"
		config = &TraceCallConfig{TraceConfig: TraceConfig{Tracer: &tracer}}
		latest = rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	)
	for _, tc := range []struct {
		name string
		args ethapi.TransactionArgs
	}{
		{
			name: "gasPrice",
			args: ethapi.TransactionArgs{From: &accounts[0].addr, To: &target, GasPrice: price, AuthorizationList: []types.SetCodeAuthorization{auth}},
		},
		{
			name: "gasPrice with accessList",
			args: ethapi.TransactionArgs{From: &accounts[0].addr, To: &target, GasPrice: price, AccessList: &types.AccessList{}, AuthorizationList: []types.SetCodeAuthorization{auth}},
		},
		{
			name: "maxFeePerGas",
			args: ethapi.TransactionArgs{From: &accounts[0].addr, To: &target, MaxFeePerGas: price, MaxPriorityFeePerGas: price, AuthorizationList: []types.SetCodeAuthorization{auth}},
		},
	} {
		result, err := NewAPI(backend).TraceCall(context.Background(), tc.args, &latest, config)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		var have map[common.Address]hexutil.Uint64
		if err := json.Unmarshal(result.(json.RawMessage), &have); err != nil {
			t.Fatalf("%s: failed to unmarshal result: %v", tc.name, err)
		}
		if len(have) != 1 || have[authority] != 5 {
			t.Errorf("%s: have authority nonces %s, want %s at nonce 5", tc.name, result, authority)
		}
	}
}

// TestTraceTransactionGasDimensionsAmsterdam checks that after Amsterdam
// (EIP-8037) the struct logger reports the transaction's block gas
// contributions and refund. The second transaction's calldata floor binds the
// execution dimension but not the receipt.
func TestTraceTransactionGasDimensionsAmsterdam(t *testing.T) {
	t.Parallel()

	var (
		accounts = newAccounts(1)
		config   = *params.MergedTestChainConfig
		genesis  = &core.Genesis{
			Config:     &config,
			Difficulty: common.Big0,
			GasLimit:   60_000_000,
			Alloc: types.GenesisAlloc{
				accounts[0].addr:                 {Balance: big.NewInt(params.Ether)},
				params.BeaconRootsAddress:        {Nonce: 1, Code: params.BeaconRootsCode, Balance: common.Big0},
				params.HistoryStorageAddress:     {Nonce: 1, Code: params.HistoryStorageCode, Balance: common.Big0},
				params.WithdrawalQueueAddress:    {Nonce: 1, Code: params.WithdrawalQueueCode, Balance: common.Big0},
				params.ConsolidationQueueAddress: {Nonce: 1, Code: params.ConsolidationQueueCode, Balance: common.Big0},
				params.BuilderDepositAddress:     {Nonce: 1, Code: params.BuilderDepositCode, Balance: common.Big0},
				params.BuilderExitAddress:        {Nonce: 1, Code: params.BuilderExitCode, Balance: common.Big0},
			},
		}
		signer = types.LatestSigner(&config)
		hashes []common.Hash
	)
	config.AmsterdamTime = new(uint64)
	backend := newTestMergedBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		// Value transfers to non-existent accounts, without and with calldata.
		for j, data := range [][]byte{nil, bytes.Repeat([]byte{0xff}, 64)} {
			to := common.BigToAddress(big.NewInt(int64(0xc0ffe + j)))
			tx, _ := types.SignNewTx(accounts[0].key, signer, &types.DynamicFeeTx{
				ChainID:   config.ChainID,
				Nonce:     uint64(j),
				To:        &to,
				Value:     big.NewInt(1),
				Gas:       0x40000,
				GasFeeCap: b.BaseFee(),
				Data:      data,
			})
			b.AddTx(tx)
			hashes = append(hashes, tx.Hash())
		}
	})
	defer backend.teardown()
	api := NewAPI(backend)

	for i, want := range [][4]uint64{
		// gas, regularGasUsed, stateGasUsed, gasRefund
		{204600, 21000, 183600, 0},
		{205624, 25096, 183600, 0},
	} {
		res, err := api.TraceTransaction(context.Background(), hashes[i], nil)
		if err != nil {
			t.Fatalf("tx %d: failed to trace transaction: %v", i, err)
		}
		var have logger.ExecutionResult
		if err := json.Unmarshal(res.(json.RawMessage), &have); err != nil {
			t.Fatalf("tx %d: failed to unmarshal result: %v", i, err)
		}
		if have.RegularGasUsed == nil || have.StateGasUsed == nil || have.GasRefund == nil {
			t.Fatalf("tx %d: missing gas dimensions: %s", i, res)
		}
		if got := [4]uint64{have.Gas, *have.RegularGasUsed, *have.StateGasUsed, *have.GasRefund}; got != want {
			t.Errorf("tx %d: gas mismatch: have %v, want %v", i, got, want)
		}
	}
}

func TestTraceTransaction(t *testing.T) {
	t.Parallel()

	// Initialize test accounts
	accounts := newAccounts(2)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Balance: big.NewInt(params.Ether)},
		},
	}
	target := common.Hash{}
	signer := types.HomesteadSigner{}
	backend := newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		// Transfer from account[0] to account[1]
		//    value: 1000 wei
		//    fee:   0 wei
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
		target = tx.Hash()
	})
	defer backend.teardown()
	api := NewAPI(backend)
	result, err := api.TraceTransaction(context.Background(), target, nil)
	if err != nil {
		t.Errorf("Failed to trace transaction %v", err)
	}
	var have *logger.ExecutionResult
	if err := json.Unmarshal(result.(json.RawMessage), &have); err != nil {
		t.Errorf("failed to unmarshal result %v", err)
	}
	if !reflect.DeepEqual(have, &logger.ExecutionResult{
		Gas:         params.TxGas,
		Failed:      false,
		ReturnValue: []byte{},
		StructLogs:  []json.RawMessage{},
	}) {
		t.Error("Transaction tracing result is different")
	}

	// Test non-existent transaction
	_, err = api.TraceTransaction(context.Background(), common.Hash{42}, nil)
	if !errors.Is(err, errTxNotFound) {
		t.Fatalf("want %v, have %v", errTxNotFound, err)
	}
}

func TestTraceBlock(t *testing.T) {
	t.Parallel()

	// Initialize test accounts
	accounts := newAccounts(3)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Balance: big.NewInt(params.Ether)},
			accounts[2].addr: {Balance: big.NewInt(params.Ether)},
		},
	}
	genBlocks := 10
	signer := types.HomesteadSigner{}
	var txHash common.Hash
	backend := newTestBackend(t, genBlocks, genesis, func(i int, b *core.BlockGen) {
		// Transfer from account[0] to account[1]
		//    value: 1000 wei
		//    fee:   0 wei
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
		txHash = tx.Hash()
	})
	defer backend.teardown()
	api := NewAPI(backend)

	var testSuite = []struct {
		blockNumber rpc.BlockNumber
		config      *TraceConfig
		want        string
		expectErr   error
	}{
		// Trace genesis block, expect error
		{
			blockNumber: rpc.BlockNumber(0),
			expectErr:   errors.New("genesis is not traceable"),
		},
		// Trace head block
		{
			blockNumber: rpc.BlockNumber(genBlocks),
			want:        fmt.Sprintf(`[{"txHash":"%v","result":{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}}]`, txHash),
		},
		// Trace non-existent block
		{
			blockNumber: rpc.BlockNumber(genBlocks + 1),
			expectErr:   fmt.Errorf("block #%d not found", genBlocks+1),
		},
		// Trace latest block
		{
			blockNumber: rpc.LatestBlockNumber,
			want:        fmt.Sprintf(`[{"txHash":"%v","result":{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}}]`, txHash),
		},
		// Trace pending block
		{
			blockNumber: rpc.PendingBlockNumber,
			want:        fmt.Sprintf(`[{"txHash":"%v","result":{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}}]`, txHash),
		},
	}
	for i, tc := range testSuite {
		result, err := api.TraceBlockByNumber(context.Background(), tc.blockNumber, tc.config)
		if tc.expectErr != nil {
			if err == nil {
				t.Errorf("test %d, want error %v", i, tc.expectErr)
				continue
			}
			if !reflect.DeepEqual(err, tc.expectErr) {
				t.Errorf("test %d: error mismatch, want %v, get %v", i, tc.expectErr, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("test %d, want no error, have %v", i, err)
			continue
		}
		have, _ := json.Marshal(result)
		want := tc.want
		if string(have) != want {
			t.Errorf("test %d, result mismatch, have\n%v\n, want\n%v\n", i, string(have), want)
		}
	}
}

func TestTracingWithOverrides(t *testing.T) {
	t.Parallel()
	// Initialize test accounts
	accounts := newAccounts(3)
	ecRecoverAddress := common.HexToAddress("0x0000000000000000000000000000000000000001")
	storageAccount := common.Address{0x13, 37}
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Balance: big.NewInt(params.Ether)},
			accounts[2].addr: {Balance: big.NewInt(params.Ether)},
			// An account with existing storage
			storageAccount: {
				Balance: new(big.Int),
				Storage: map[common.Hash]common.Hash{
					common.HexToHash("0x03"): common.HexToHash("0x33"),
					common.HexToHash("0x04"): common.HexToHash("0x44"),
				},
			},
		},
	}
	genBlocks := 10
	signer := types.HomesteadSigner{}
	backend := newTestBackend(t, genBlocks, genesis, func(i int, b *core.BlockGen) {
		// Transfer from account[0] to account[1]
		//    value: 1000 wei
		//    fee:   0 wei
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
	})
	defer backend.teardown()
	api := NewAPI(backend)
	randomAccounts := newAccounts(3)

	type res struct {
		Gas         int
		Failed      bool
		ReturnValue string
	}

	var testSuite = []struct {
		blockNumber rpc.BlockNumber
		call        ethapi.TransactionArgs
		config      *TraceCallConfig
		expectErr   error
		want        string
	}{
		// Call which can only succeed if state is state overridden
		{
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From:  &randomAccounts[0].addr,
				To:    &randomAccounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					randomAccounts[0].addr: override.OverrideAccount{Balance: newRPCBalance(new(big.Int).Mul(big.NewInt(1), big.NewInt(params.Ether)))},
				},
			},
			want: `{"gas":21000,"failed":false,"returnValue":"0x"}`,
		},
		// Invalid call without state overriding
		{
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From:  &randomAccounts[0].addr,
				To:    &randomAccounts[1].addr,
				Value: (*hexutil.Big)(big.NewInt(1000)),
			},
			config:    &TraceCallConfig{},
			expectErr: core.ErrInsufficientFunds,
		},
		// Successful simple contract call
		//
		// // SPDX-License-Identifier: GPL-3.0
		//
		//  pragma solidity >=0.7.0 <0.8.0;
		//
		//  /**
		//   * @title Storage
		//   * @dev Store & retrieve value in a variable
		//   */
		//  contract Storage {
		//      uint256 public number;
		//      constructor() {
		//          number = block.number;
		//      }
		//  }
		{
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &randomAccounts[2].addr,
				Data: newRPCBytes(common.Hex2Bytes("8381f58a")), // call number()
			},
			config: &TraceCallConfig{
				//Tracer: &tracer,
				StateOverrides: &override.StateOverride{
					randomAccounts[2].addr: override.OverrideAccount{
						Code:      newRPCBytes(common.Hex2Bytes("6080604052348015600f57600080fd5b506004361060285760003560e01c80638381f58a14602d575b600080fd5b60336049565b6040518082815260200191505060405180910390f35b6000548156fea2646970667358221220eab35ffa6ab2adfe380772a48b8ba78e82a1b820a18fcb6f59aa4efb20a5f60064736f6c63430007040033")),
						StateDiff: newStates([]common.Hash{{}}, []common.Hash{common.BigToHash(big.NewInt(123))}),
					},
				},
			},
			want: `{"gas":23347,"failed":false,"returnValue":"0x000000000000000000000000000000000000000000000000000000000000007b"}`,
		},
		{ // Override blocknumber
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &accounts[0].addr,
				// BLOCKNUMBER PUSH1 MSTORE
				Input: newRPCBytes(common.Hex2Bytes("4360005260206000f3")),
			},
			config: &TraceCallConfig{
				BlockOverrides: &override.BlockOverrides{Number: (*hexutil.Big)(big.NewInt(0x1337))},
			},
			want: `{"gas":59537,"failed":false,"returnValue":"0x0000000000000000000000000000000000000000000000000000000000001337"}`,
		},
		{ // Override blocknumber, and query a blockhash
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &accounts[0].addr,
				Input: &hexutil.Bytes{
					0x60, 0x00, 0x40, // BLOCKHASH(0)
					0x60, 0x00, 0x52, // STORE memory offset 0
					0x61, 0x13, 0x36, 0x40, // BLOCKHASH(0x1336)
					0x60, 0x20, 0x52, // STORE memory offset 32
					0x61, 0x13, 0x37, 0x40, // BLOCKHASH(0x1337)
					0x60, 0x40, 0x52, // STORE memory offset 64
					0x60, 0x60, 0x60, 0x00, 0xf3, // RETURN (0-96)

				}, // blocknumber
			},
			config: &TraceCallConfig{
				BlockOverrides: &override.BlockOverrides{Number: (*hexutil.Big)(big.NewInt(0x1337))},
			},
			want: `{"gas":72666,"failed":false,"returnValue":"0x000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000"}`,
		},
		{ // Override blocknumber with block n+1 and deploy a zero-prefixed blockhash (resolves issue #32175)
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &accounts[0].addr,
				Input: newRPCBytes([]byte{
					byte(vm.PUSH1), byte(genBlocks),
					byte(vm.BLOCKHASH),
					byte(vm.PUSH1), 0x01,
					byte(vm.MSTORE),
					byte(vm.PUSH1), 0x21,
					byte(vm.PUSH1), 0x00,
					byte(vm.RETURN),
				}),
			},
			config: &TraceCallConfig{
				BlockOverrides: &override.BlockOverrides{Number: (*hexutil.Big)(big.NewInt(int64(genBlocks + 1)))},
			},
			want: fmt.Sprintf(`{"gas":59805,"failed":false,"returnValue":"0x00%x"}`, backend.chain.GetHeaderByNumber(uint64(genBlocks)).Hash()),
		},
		/*
			pragma solidity =0.8.12;

			contract Test {
			    uint private x;

			    function test2() external {
			        x = 1337;
			        revert();
			    }

			    function test() external returns (uint) {
			        x = 1;
			        try this.test2() {} catch (bytes memory) {}
			        return x;
			    }
			}
		*/
		{ // First with only code override, not storage override
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &randomAccounts[2].addr,
				Data: newRPCBytes(common.Hex2Bytes("f8a8fd6d")), //
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					randomAccounts[2].addr: override.OverrideAccount{
						Code: newRPCBytes(common.Hex2Bytes("6080604052348015600f57600080fd5b506004361060325760003560e01c806366e41cb7146037578063f8a8fd6d14603f575b600080fd5b603d6057565b005b60456062565b60405190815260200160405180910390f35b610539600090815580fd5b60006001600081905550306001600160a01b03166366e41cb76040518163ffffffff1660e01b8152600401600060405180830381600087803b15801560a657600080fd5b505af192505050801560b6575060015b60e9573d80801560e1576040519150601f19603f3d011682016040523d82523d6000602084013e60e6565b606091505b50505b506000549056fea26469706673582212205ce45de745a5308f713cb2f448589177ba5a442d1a2eff945afaa8915961b4d064736f6c634300080c0033")),
					},
				},
			},
			want: `{"gas":44100,"failed":false,"returnValue":"0x0000000000000000000000000000000000000000000000000000000000000001"}`,
		},
		{ // Same again, this time with storage override
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &randomAccounts[2].addr,
				Data: newRPCBytes(common.Hex2Bytes("f8a8fd6d")), //
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					randomAccounts[2].addr: override.OverrideAccount{
						Code:  newRPCBytes(common.Hex2Bytes("6080604052348015600f57600080fd5b506004361060325760003560e01c806366e41cb7146037578063f8a8fd6d14603f575b600080fd5b603d6057565b005b60456062565b60405190815260200160405180910390f35b610539600090815580fd5b60006001600081905550306001600160a01b03166366e41cb76040518163ffffffff1660e01b8152600401600060405180830381600087803b15801560a657600080fd5b505af192505050801560b6575060015b60e9573d80801560e1576040519150601f19603f3d011682016040523d82523d6000602084013e60e6565b606091505b50505b506000549056fea26469706673582212205ce45de745a5308f713cb2f448589177ba5a442d1a2eff945afaa8915961b4d064736f6c634300080c0033")),
						State: newStates([]common.Hash{{}}, []common.Hash{{}}),
					},
				},
			},
			//want: `{"gas":46900,"failed":false,"returnValue":"0000000000000000000000000000000000000000000000000000000000000539"}`,
			want: `{"gas":44100,"failed":false,"returnValue":"0x0000000000000000000000000000000000000000000000000000000000000001"}`,
		},
		{ // No state override
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &storageAccount,
				Data: newRPCBytes(common.Hex2Bytes("f8a8fd6d")), //
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					storageAccount: override.OverrideAccount{
						Code: newRPCBytes([]byte{
							// SLOAD(3) + SLOAD(4) (which is 0x77)
							byte(vm.PUSH1), 0x04,
							byte(vm.SLOAD),
							byte(vm.PUSH1), 0x03,
							byte(vm.SLOAD),
							byte(vm.ADD),
							// 0x77 -> MSTORE(0)
							byte(vm.PUSH1), 0x00,
							byte(vm.MSTORE),
							// RETURN (0, 32)
							byte(vm.PUSH1), 32,
							byte(vm.PUSH1), 00,
							byte(vm.RETURN),
						}),
					},
				},
			},
			want: `{"gas":25288,"failed":false,"returnValue":"0x0000000000000000000000000000000000000000000000000000000000000077"}`,
		},
		{ // Full state override
			// The original storage is
			// 3: 0x33
			// 4: 0x44
			// With a full override, where we set 3:0x11, the slot 4 should be
			// removed. So SLOT(3)+SLOT(4) should be 0x11.
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &storageAccount,
				Data: newRPCBytes(common.Hex2Bytes("f8a8fd6d")), //
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					storageAccount: override.OverrideAccount{
						Code: newRPCBytes([]byte{
							// SLOAD(3) + SLOAD(4) (which is now 0x11 + 0x00)
							byte(vm.PUSH1), 0x04,
							byte(vm.SLOAD),
							byte(vm.PUSH1), 0x03,
							byte(vm.SLOAD),
							byte(vm.ADD),
							// 0x11 -> MSTORE(0)
							byte(vm.PUSH1), 0x00,
							byte(vm.MSTORE),
							// RETURN (0, 32)
							byte(vm.PUSH1), 32,
							byte(vm.PUSH1), 00,
							byte(vm.RETURN),
						}),
						State: newStates(
							[]common.Hash{common.HexToHash("0x03")},
							[]common.Hash{common.HexToHash("0x11")}),
					},
				},
			},
			want: `{"gas":25288,"failed":false,"returnValue":"0x0000000000000000000000000000000000000000000000000000000000000011"}`,
		},
		{ // Partial state override
			// The original storage is
			// 3: 0x33
			// 4: 0x44
			// With a partial override, where we set 3:0x11, the slot 4 as before.
			// So SLOT(3)+SLOT(4) should be 0x55.
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &storageAccount,
				Data: newRPCBytes(common.Hex2Bytes("f8a8fd6d")), //
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					storageAccount: override.OverrideAccount{
						Code: newRPCBytes([]byte{
							// SLOAD(3) + SLOAD(4) (which is now 0x11 + 0x44)
							byte(vm.PUSH1), 0x04,
							byte(vm.SLOAD),
							byte(vm.PUSH1), 0x03,
							byte(vm.SLOAD),
							byte(vm.ADD),
							// 0x55 -> MSTORE(0)
							byte(vm.PUSH1), 0x00,
							byte(vm.MSTORE),
							// RETURN (0, 32)
							byte(vm.PUSH1), 32,
							byte(vm.PUSH1), 00,
							byte(vm.RETURN),
						}),
						StateDiff: map[common.Hash]common.Hash{
							common.HexToHash("0x03"): common.HexToHash("0x11"),
						},
					},
				},
			},
			want: `{"gas":25288,"failed":false,"returnValue":"0x0000000000000000000000000000000000000000000000000000000000000055"}`,
		},
		{ // Call to precompile ECREC (0x01), but code was modified to add 1 to input
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &ecRecoverAddress,
				Data: newRPCBytes(common.Hex2Bytes("0000000000000000000000000000000000000000000000000000000000000001")),
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					randomAccounts[0].addr: override.OverrideAccount{
						Balance: newRPCBalance(new(big.Int).Mul(big.NewInt(1), big.NewInt(params.Ether))),
					},
					ecRecoverAddress: override.OverrideAccount{
						// The code below adds one to input
						Code:             newRPCBytes(common.Hex2Bytes("60003560010160005260206000f3")),
						MovePrecompileTo: &randomAccounts[2].addr,
					},
				},
			},
			want: `{"gas":21167,"failed":false,"returnValue":"0x0000000000000000000000000000000000000000000000000000000000000002"}`,
		},
		{ // Call to ECREC Precompiled on a different address, expect the original behaviour of ECREC precompile
			blockNumber: rpc.LatestBlockNumber,
			call: ethapi.TransactionArgs{
				From: &randomAccounts[0].addr,
				To:   &randomAccounts[2].addr, // Moved EcRecover
				Data: newRPCBytes(common.Hex2Bytes("82f3df49d3645876de6313df2bbe9fbce593f21341a7b03acdb9423bc171fcc9000000000000000000000000000000000000000000000000000000000000001cba13918f50da910f2d55a7ea64cf716ba31dad91856f45908dde900530377d8a112d60f36900d18eb8f9d3b4f85a697b545085614509e3520e4b762e35d0d6bd")),
			},
			config: &TraceCallConfig{
				StateOverrides: &override.StateOverride{
					randomAccounts[0].addr: override.OverrideAccount{
						Balance: newRPCBalance(new(big.Int).Mul(big.NewInt(1), big.NewInt(params.Ether))),
					},
					ecRecoverAddress: override.OverrideAccount{
						// The code below adds one to input
						Code:             newRPCBytes(common.Hex2Bytes("60003560010160005260206000f3")),
						MovePrecompileTo: &randomAccounts[2].addr, // Move EcRecover to this address
					},
				},
			},
			want: `{"gas":25664,"failed":false,"returnValue":"0x000000000000000000000000c6e93f4c1920eaeaa1e699f76a7a8c18e3056074"}`,
		},
	}
	for i, tc := range testSuite {
		result, err := api.TraceCall(context.Background(), tc.call, &rpc.BlockNumberOrHash{BlockNumber: &tc.blockNumber}, tc.config)
		if tc.expectErr != nil {
			if err == nil {
				t.Errorf("test %d: want error %v, have nothing", i, tc.expectErr)
				continue
			}
			if !errors.Is(err, tc.expectErr) {
				t.Errorf("test %d: error mismatch, want %v, have %v", i, tc.expectErr, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("test %d: want no error, have %v", i, err)
			continue
		}
		// Turn result into res-struct
		var (
			have res
			want res
		)
		resBytes, _ := json.Marshal(result)
		json.Unmarshal(resBytes, &have)
		json.Unmarshal([]byte(tc.want), &want)
		if !reflect.DeepEqual(have, want) {
			t.Logf("result: %v\n", string(resBytes))
			t.Errorf("test %d, result mismatch, have\n%v\n, want\n%v\n", i, have, want)
		}
	}
}

func TestTraceTransactionRefundAndStorageSnapshots(t *testing.T) {
	t.Parallel()

	accounts := newAccounts(1)
	contract := common.HexToAddress("0x00000000000000000000000000000000deadbeef")
	slot0 := common.BigToHash(big.NewInt(0))
	txSigner := types.HomesteadSigner{}
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			contract: {
				Nonce: 1,
				Code: []byte{
					byte(vm.PUSH1), 0x00,
					byte(vm.SLOAD),
					byte(vm.POP),
					byte(vm.PUSH1), 0x00,
					byte(vm.PUSH1), 0x00,
					byte(vm.SSTORE),
					byte(vm.STOP),
				},
				Storage: map[common.Hash]common.Hash{
					slot0: common.BigToHash(big.NewInt(1)),
				},
			},
		},
	}
	var target common.Hash
	backend := newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    0,
			To:       &contract,
			Value:    big.NewInt(0),
			Gas:      100000,
			GasPrice: b.BaseFee(),
		}), txSigner, accounts[0].key)
		b.AddTx(tx)
		target = tx.Hash()
	})
	defer backend.teardown()

	api := NewAPI(backend)
	result, err := api.TraceTransaction(context.Background(), target, nil)
	if err != nil {
		t.Fatalf("failed to trace refunding transaction: %v", err)
	}
	var traced tracedOpcodeResult
	if err := json.Unmarshal(result.(json.RawMessage), &traced); err != nil {
		t.Fatalf("failed to unmarshal trace result: %v", err)
	}
	if traced.Failed {
		t.Fatal("expected refunding transaction to succeed")
	}
	if traced.ReturnValue != "0x" {
		t.Fatalf("unexpected return value: have %s want 0x", traced.ReturnValue)
	}
	slotHex := slot0.Hex()
	oneHex := common.BigToHash(big.NewInt(1)).Hex()
	zeroHex := common.Hash{}.Hex()
	var (
		foundSloadSnapshot  bool
		foundSstoreSnapshot bool
		foundRefund         bool
	)
	for _, log := range traced.StructLogs {
		switch log.Op {
		case "SLOAD":
			if got := log.Storage[slotHex]; got == oneHex {
				foundSloadSnapshot = true
			}
		case "SSTORE":
			if got := log.Storage[slotHex]; got == zeroHex {
				foundSstoreSnapshot = true
			}
		}
		if log.Refund != nil && *log.Refund > 0 {
			foundRefund = true
		}
	}
	if !foundSloadSnapshot {
		t.Fatal("expected SLOAD snapshot to include the pre-existing non-zero storage value")
	}
	if !foundSstoreSnapshot {
		t.Fatal("expected SSTORE snapshot to include the post-write zeroed storage value")
	}
	if !foundRefund {
		t.Fatal("expected at least one structLog entry with a non-zero refund field")
	}
}

func TestTraceTransactionFailureReturnValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		code            []byte
		wantReturnValue string
		wantCost        uint64
		wantError       string
		wantSteps       int
		wantStack       []string
	}{
		{
			name: "revert preserves return data",
			code: []byte{
				byte(vm.PUSH1), 0x2a,
				byte(vm.PUSH1), 0x00,
				byte(vm.MSTORE),
				byte(vm.PUSH1), 0x40,
				byte(vm.PUSH1), 0x00,
				byte(vm.REVERT),
			},
			wantReturnValue: "0x000000000000000000000000000000000000000000000000000000000000002a" +
				"0000000000000000000000000000000000000000000000000000000000000000",
			wantCost:  3,
			wantSteps: 6,
			wantStack: []string{"0x40", "0x0"},
		},
		{
			name: "hard failure clears return data",
			code: []byte{
				byte(vm.INVALID),
			},
			wantReturnValue: "0x",
			wantError:       "invalid opcode: INVALID",
			wantSteps:       1,
		},
		{
			name: "invalid jump reports error on the original step",
			code: []byte{
				byte(vm.PUSH1), 0x00,
				byte(vm.JUMP),
			},
			wantReturnValue: "0x",
			wantError:       vm.ErrInvalidJump.Error(),
			wantSteps:       2,
			wantStack:       []string{"0x0"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			accounts := newAccounts(1)
			contract := common.HexToAddress("0x00000000000000000000000000000000deadbeef")
			txSigner := types.HomesteadSigner{}
			genesis := &core.Genesis{
				Config: params.TestChainConfig,
				Alloc: types.GenesisAlloc{
					accounts[0].addr: {Balance: big.NewInt(params.Ether)},
					contract: {
						Nonce: 1,
						Code:  tc.code,
					},
				},
			}
			var target common.Hash
			backend := newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
				tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
					Nonce:    0,
					To:       &contract,
					Value:    big.NewInt(0),
					Gas:      100000,
					GasPrice: b.BaseFee(),
				}), txSigner, accounts[0].key)
				b.AddTx(tx)
				target = tx.Hash()
			})
			defer backend.teardown()

			api := NewAPI(backend)
			result, err := api.TraceTransaction(context.Background(), target, nil)
			if err != nil {
				t.Fatalf("failed to trace transaction: %v", err)
			}
			var traced tracedOpcodeResult
			if err := json.Unmarshal(result.(json.RawMessage), &traced); err != nil {
				t.Fatalf("failed to unmarshal trace result: %v", err)
			}
			if !traced.Failed {
				t.Fatal("expected traced transaction to fail")
			}
			if traced.ReturnValue != tc.wantReturnValue {
				t.Fatalf("unexpected returnValue: have %s want %s", traced.ReturnValue, tc.wantReturnValue)
			}
			if len(traced.StructLogs) != tc.wantSteps {
				t.Fatalf("got %d opcode records, want %d", len(traced.StructLogs), tc.wantSteps)
			}
			last := traced.StructLogs[len(traced.StructLogs)-1]
			if last.Op != vm.OpCode(tc.code[len(tc.code)-1]).String() || last.GasCost == nil || *last.GasCost != tc.wantCost || last.Error != tc.wantError {
				t.Fatalf("unexpected final opcode record: %+v", last)
			}
			if !slices.Equal(last.Stack, tc.wantStack) {
				t.Errorf("final stack = %v, want pre-execution stack %v", last.Stack, tc.wantStack)
			}
		})
	}
}

type Account struct {
	key  *ecdsa.PrivateKey
	addr common.Address
}

func newAccounts(n int) (accounts []Account) {
	for i := 0; i < n; i++ {
		key, _ := crypto.GenerateKey()
		addr := crypto.PubkeyToAddress(key.PublicKey)
		accounts = append(accounts, Account{key: key, addr: addr})
	}
	slices.SortFunc(accounts, func(a, b Account) int { return a.addr.Cmp(b.addr) })
	return accounts
}

func newRPCBalance(balance *big.Int) *hexutil.Big {
	rpcBalance := (*hexutil.Big)(balance)
	return rpcBalance
}

func newRPCBytes(bytes []byte) *hexutil.Bytes {
	rpcBytes := hexutil.Bytes(bytes)
	return &rpcBytes
}

func newStates(keys []common.Hash, vals []common.Hash) map[common.Hash]common.Hash {
	if len(keys) != len(vals) {
		panic("invalid input")
	}
	m := make(map[common.Hash]common.Hash)
	for i := 0; i < len(keys); i++ {
		m[keys[i]] = vals[i]
	}
	return m
}

func TestTraceChain(t *testing.T) {
	// Initialize test accounts
	accounts := newAccounts(3)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Balance: big.NewInt(params.Ether)},
			accounts[2].addr: {Balance: big.NewInt(params.Ether)},
		},
	}
	genBlocks := 50
	signer := types.HomesteadSigner{}

	var (
		ref   atomic.Uint32 // total refs has made
		rel   atomic.Uint32 // total rels has made
		nonce uint64
	)
	backend := newTestBackend(t, genBlocks, genesis, func(i int, b *core.BlockGen) {
		// Transfer from account[0] to account[1]
		//    value: 1000 wei
		//    fee:   0 wei
		for j := 0; j < i+1; j++ {
			tx, _ := types.SignTx(types.NewTransaction(nonce, accounts[1].addr, big.NewInt(1000), params.TxGas, b.BaseFee(), nil), signer, accounts[0].key)
			b.AddTx(tx)
			nonce += 1
		}
	})
	defer backend.teardown()
	backend.refHook = func() { ref.Add(1) }
	backend.relHook = func() { rel.Add(1) }
	api := NewAPI(backend)

	single := `{"txHash":"0x0000000000000000000000000000000000000000000000000000000000000000","result":{"gas":21000,"failed":false,"returnValue":"0x","structLogs":[]}}`
	var cases = []struct {
		start  uint64
		end    uint64
		config *TraceConfig
	}{
		{0, 50, nil},  // the entire chain range, blocks [1, 50]
		{10, 20, nil}, // the middle chain range, blocks [11, 20]
	}
	for _, c := range cases {
		ref.Store(0)
		rel.Store(0)

		from, _ := api.blockByNumber(context.Background(), rpc.BlockNumber(c.start))
		to, _ := api.blockByNumber(context.Background(), rpc.BlockNumber(c.end))
		resCh := api.traceChain(from, to, c.config, nil)

		next := c.start + 1
		for result := range resCh {
			if have, want := uint64(result.Block), next; have != want {
				t.Fatalf("unexpected tracing block, have %d want %d", have, want)
			}
			if have, want := len(result.Traces), int(next); have != want {
				t.Fatalf("unexpected result length, have %d want %d", have, want)
			}
			for _, trace := range result.Traces {
				trace.TxHash = common.Hash{}
				blob, _ := json.Marshal(trace)
				if have, want := string(blob), single; have != want {
					t.Fatalf("unexpected tracing result, have\n%v\nwant:\n%v", have, want)
				}
			}
			next += 1
		}
		if next != c.end+1 {
			t.Error("Missing tracing block")
		}

		if nref, nrel := ref.Load(), rel.Load(); nref != nrel {
			t.Errorf("Ref and deref actions are not equal, ref %d rel %d", nref, nrel)
		}
	}
}

// newTestMergedBackend creates a post-merge chain
func newTestMergedBackend(t *testing.T, n int, gspec *core.Genesis, generator func(i int, b *core.BlockGen)) *testBackend {
	backend := &testBackend{
		chainConfig: gspec.Config,
		engine:      beacon.New(ethash.NewFaker()),
		chaindb:     rawdb.NewMemoryDatabase(),
	}
	// Generate blocks for testing
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, backend.engine, n, generator)

	// Import the canonical chain
	options := &core.BlockChainConfig{
		TrieCleanLimit: 256,
		TrieDirtyLimit: 256,
		TrieTimeLimit:  5 * time.Minute,
		SnapshotLimit:  0,
		ArchiveMode:    true, // Archive mode
	}
	chain, err := core.NewBlockChain(backend.chaindb, gspec, backend.engine, options)
	if err != nil {
		t.Fatalf("failed to create tester chain: %v", err)
	}
	if n, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("block %d: failed to insert into chain: %v", n, err)
	}
	backend.chain = chain
	return backend
}

func TestTraceBlockWithBasefee(t *testing.T) {
	t.Parallel()
	accounts := newAccounts(1)
	target := common.HexToAddress("0x1111111111111111111111111111111111111111")
	alloc := core.SystemContractAllocs()
	alloc[accounts[0].addr] = types.Account{Balance: big.NewInt(1 * params.Ether)}
	alloc[target] = types.Account{Nonce: 1, Code: []byte{
		byte(vm.BASEFEE), byte(vm.STOP),
	}}
	genesis := &core.Genesis{
		Config: params.AllDevChainProtocolChanges,
		Alloc:  alloc,
	}
	genBlocks := 1
	signer := types.HomesteadSigner{}
	var txHash common.Hash
	var baseFee = new(big.Int)
	backend := newTestMergedBackend(t, genBlocks, genesis, func(i int, b *core.BlockGen) {
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    uint64(i),
			To:       &target,
			Value:    big.NewInt(0),
			Gas:      5 * params.TxGas,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
		txHash = tx.Hash()
		baseFee.Set(b.BaseFee())
	})
	defer backend.teardown()
	api := NewAPI(backend)

	var testSuite = []struct {
		blockNumber rpc.BlockNumber
		config      *TraceConfig
		want        string
	}{
		// Trace head block
		{
			blockNumber: rpc.BlockNumber(genBlocks),
			want:        fmt.Sprintf(`[{"txHash":"%#x","result":{"gas":15002,"failed":false,"returnValue":"0x","structLogs":[{"pc":0,"op":"BASEFEE","gas":90000,"gasCost":2,"depth":1,"stack":[]},{"pc":1,"op":"STOP","gas":89998,"gasCost":0,"depth":1,"stack":["%#x"]}],"regularGasUsed":15002,"stateGasUsed":0,"gasRefund":0}}]`, txHash, baseFee),
		},
	}
	for i, tc := range testSuite {
		result, err := api.TraceBlockByNumber(context.Background(), tc.blockNumber, tc.config)
		if err != nil {
			t.Errorf("test %d, want no error, have %v", i, err)
			continue
		}
		have, _ := json.Marshal(result)
		want := tc.want
		if string(have) != want {
			t.Errorf("test %d, result mismatch\nhave: %v\nwant: %v\n", i, string(have), want)
		}
	}
}

func TestStandardTraceBlockToFile(t *testing.T) {
	var (
		// A sender who makes transactions, has some funds
		key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		address = crypto.PubkeyToAddress(key.PublicKey)
		funds   = big.NewInt(1000000000000000)

		// first contract the sender transacts with
		aa     = common.HexToAddress("0x7217d81b76bdd8707601e959454e3d776aee5f43")
		aaCode = []byte{byte(vm.PUSH1), 0x00, byte(vm.POP)}

		// second contract the sender transacts with
		bb     = common.HexToAddress("0x7217d81b76bdd8707601e959454e3d776aee5f44")
		bbCode = []byte{byte(vm.PUSH2), 0x00, 0x01, byte(vm.POP)}
	)

	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			address: {Balance: funds},
			aa: {
				Code:    aaCode,
				Nonce:   1,
				Balance: big.NewInt(0),
			},
			bb: {
				Code:    bbCode,
				Nonce:   1,
				Balance: big.NewInt(0),
			},
		},
	}
	txHashes := make([]common.Hash, 0, 2)
	backend := newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		b.SetCoinbase(common.Address{1})
		// first tx to aa
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    0,
			To:       &aa,
			Value:    big.NewInt(0),
			Gas:      50000,
			GasPrice: b.BaseFee(),
			Data:     nil,
		}), types.HomesteadSigner{}, key)
		b.AddTx(tx)
		txHashes = append(txHashes, tx.Hash())
		// second tx to bb
		tx, _ = types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    1,
			To:       &bb,
			Value:    big.NewInt(1),
			Gas:      100000,
			GasPrice: b.BaseFee(),
			Data:     nil,
		}), types.HomesteadSigner{}, key)
		b.AddTx(tx)
		txHashes = append(txHashes, tx.Hash())
	})
	defer backend.teardown()

	var testSuite = []struct {
		blockNumber rpc.BlockNumber
		config      *StdTraceConfig
		want        []string
	}{
		{
			// test that all traces in the block were outputted if no trace config is specified
			blockNumber: rpc.LatestBlockNumber,
			config:      nil,
			want: []string{
				`{"pc":0,"op":96,"gas":"0x7148","gasCost":"0x3","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"PUSH1"}
{"pc":2,"op":80,"gas":"0x7145","gasCost":"0x2","memSize":0,"stack":["0x0"],"depth":1,"refund":0,"opName":"POP"}
{"pc":3,"op":0,"gas":"0x7143","gasCost":"0x0","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"STOP"}
{"output":"","gasUsed":"0x5"}
`,
				`{"pc":0,"op":97,"gas":"0x13498","gasCost":"0x3","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"PUSH2"}
{"pc":3,"op":80,"gas":"0x13495","gasCost":"0x2","memSize":0,"stack":["0x1"],"depth":1,"refund":0,"opName":"POP"}
{"pc":4,"op":0,"gas":"0x13493","gasCost":"0x0","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"STOP"}
{"output":"","gasUsed":"0x5"}
`,
			},
		},
		{
			// test that only a specific tx is traced if specified
			blockNumber: rpc.LatestBlockNumber,
			config:      &StdTraceConfig{TxHash: txHashes[1]},
			want: []string{
				`{"pc":0,"op":97,"gas":"0x13498","gasCost":"0x3","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"PUSH2"}
{"pc":3,"op":80,"gas":"0x13495","gasCost":"0x2","memSize":0,"stack":["0x1"],"depth":1,"refund":0,"opName":"POP"}
{"pc":4,"op":0,"gas":"0x13493","gasCost":"0x0","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"STOP"}
{"output":"","gasUsed":"0x5"}
`,
			},
		},
	}

	api := NewAPI(backend)
	for i, tc := range testSuite {
		block, _ := api.blockByNumber(context.Background(), tc.blockNumber)
		txTraces, err := api.StandardTraceBlockToFile(context.Background(), block.Hash(), tc.config)
		if err != nil {
			t.Fatalf("test index %d received error %v", i, err)
		}
		for j, traceFileName := range txTraces {
			traceReceived, err := os.ReadFile(traceFileName)
			if err != nil {
				t.Fatalf("could not read trace file: %v", err)
			}
			if tc.want[j] != string(traceReceived) {
				t.Fatalf("unexpected trace result.  expected\n'%s'\n\nreceived\n'%s'\n", tc.want[j], string(traceReceived))
			}
		}
	}
}

func TestTraceBadBlock(t *testing.T) {
	t.Parallel()

	var (
		accounts        = newAccounts(2)
		storageContract = common.HexToAddress("0x00000000000000000000000000000000deadbeef")
		signer          = types.HomesteadSigner{}
		txHashes        = make([]common.Hash, 0, 2)
		genesis         = &core.Genesis{
			Config: params.TestChainConfig,
			Alloc: types.GenesisAlloc{
				accounts[0].addr: {Balance: big.NewInt(params.Ether)},
				accounts[1].addr: {Balance: big.NewInt(params.Ether)},
				storageContract: {
					Nonce:   1,
					Balance: big.NewInt(0),
					Code: []byte{
						byte(vm.PUSH1), 0x2a, // push 42
						byte(vm.PUSH1), 0x00, // push slot 0
						byte(vm.SSTORE), // sstore(0, 42)
						byte(vm.STOP),
					},
				},
			},
		}
	)
	backend := newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		// tx 0: plain transfer
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    0,
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
		txHashes = append(txHashes, tx.Hash())

		// tx 1: call storage contract (executes PUSH1, PUSH1, SSTORE, STOP)
		tx, _ = types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    1,
			To:       &storageContract,
			Value:    big.NewInt(0),
			Gas:      50000,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
		txHashes = append(txHashes, tx.Hash())
	})
	defer backend.teardown()

	// Write the block as a bad block so parent state is available
	block := backend.chain.GetBlockByNumber(1)
	rawdb.WriteBadBlock(backend.chaindb, block)

	api := NewAPI(backend)
	result, err := api.TraceBadBlock(context.Background(), block.Hash(), nil)
	if err != nil {
		t.Fatalf("want no error, have %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 tx traces, got %d", len(result))
	}

	// First tx: plain transfer
	have, _ := json.Marshal(result)
	var traces []struct {
		TxHash common.Hash `json:"txHash"`
		Result struct {
			Gas        uint64            `json:"gas"`
			Failed     bool              `json:"failed"`
			StructLogs []json.RawMessage `json:"structLogs"`
		} `json:"result"`
	}
	if err := json.Unmarshal(have, &traces); err != nil {
		t.Fatalf("failed to unmarshal traces: %v", err)
	}
	if traces[0].TxHash != txHashes[0] {
		t.Errorf("tx 0: hash mismatch, have %v, want %v", traces[0].TxHash, txHashes[0])
	}
	if traces[0].Result.Gas != params.TxGas {
		t.Errorf("tx 0: gas mismatch, have %d, want %d", traces[0].Result.Gas, params.TxGas)
	}
	if len(traces[0].Result.StructLogs) != 0 {
		t.Errorf("tx 0: expected empty structLogs for plain transfer, got %d entries", len(traces[0].Result.StructLogs))
	}

	// Second tx: contract call
	if traces[1].TxHash != txHashes[1] {
		t.Errorf("tx 1: hash mismatch, have %v, want %v", traces[1].TxHash, txHashes[1])
	}
	if traces[1].Result.Failed {
		t.Error("tx 1: expected success, got failed")
	}
	// Contract has 4 opcodes: PUSH1, PUSH1, SSTORE, STOP
	if len(traces[1].Result.StructLogs) != 4 {
		t.Errorf("tx 1: expected 4 structLog entries for contract call, got %d", len(traces[1].Result.StructLogs))
	}

	// Non-existent bad block
	_, err = api.TraceBadBlock(context.Background(), common.Hash{42}, nil)
	if err == nil {
		t.Fatal("want error for non-existent bad block, have none")
	}
	wantErr := fmt.Sprintf("bad block %#x not found", common.Hash{42})
	if err.Error() != wantErr {
		t.Errorf("error mismatch, want '%s', have '%v'", wantErr, err)
	}
}

func TestIntermediateRoots(t *testing.T) {
	t.Parallel()

	// Initialize test accounts and a contract that writes to storage.
	var (
		accounts        = newAccounts(2)
		storageContract = common.HexToAddress("0x00000000000000000000000000000000deadbeef")
		signer          = types.HomesteadSigner{}
		genesis         = &core.Genesis{
			Config: params.TestChainConfig,
			Alloc: types.GenesisAlloc{
				accounts[0].addr: {Balance: big.NewInt(params.Ether)},
				accounts[1].addr: {Balance: big.NewInt(params.Ether)},
				// Contract: SSTORE(CALLVALUE, CALLVALUE)
				storageContract: {
					Nonce:   1,
					Balance: big.NewInt(0),
					Code: []byte{
						byte(vm.CALLVALUE),
						byte(vm.CALLVALUE),
						byte(vm.SSTORE),
						byte(vm.STOP),
					},
				},
			},
		}
	)
	backend := newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		// tx 0: plain transfer
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    0,
			To:       &accounts[1].addr,
			Value:    big.NewInt(1000),
			Gas:      params.TxGas,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)

		// tx 1: sstore(1, 1)
		tx, _ = types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    1,
			To:       &storageContract,
			Value:    big.NewInt(1),
			Gas:      50000,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)

		// tx 2: sstore(2, 2)
		tx, _ = types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    2,
			To:       &storageContract,
			Value:    big.NewInt(2),
			Gas:      50000,
			GasPrice: b.BaseFee(),
			Data:     nil}),
			signer, accounts[0].key)
		b.AddTx(tx)
	})
	defer backend.teardown()

	api := NewAPI(backend)
	block := backend.chain.GetBlockByNumber(1)

	// Should return one root per tx
	roots, err := api.IntermediateRoots(context.Background(), block.Hash(), nil)
	if err != nil {
		t.Fatalf("want no error, have %v", err)
	}
	if len(roots) != 3 {
		t.Fatalf("root count mismatch, have %d, want 3", len(roots))
	}
	for i, root := range roots {
		if root == (common.Hash{}) {
			t.Errorf("root[%d] should not be zero", i)
		}
	}
	if roots[0] == roots[1] {
		t.Error("root[0] and root[1] should differ (transfer vs sstore)")
	}
	if roots[1] == roots[2] {
		t.Error("root[1] and root[2] should differ (sstore to different slots)")
	}

	// Intermediate roots of a bad block
	rawdb.WriteBadBlock(backend.chaindb, block)
	badRoots, err := api.IntermediateRoots(context.Background(), block.Hash(), nil)
	if err != nil {
		t.Fatalf("want no error for bad block fallback, have %v", err)
	}
	if !reflect.DeepEqual(roots, badRoots) {
		t.Errorf("bad block roots mismatch, have %v, want %v", badRoots, roots)
	}

	// Genesis block: should return error
	genesisBlock := backend.chain.GetBlockByNumber(0)
	_, err = api.IntermediateRoots(context.Background(), genesisBlock.Hash(), nil)
	if err == nil || err.Error() != "genesis is not traceable" {
		t.Fatalf("want 'genesis is not traceable' error, have %v", err)
	}

	// Non-existent block: should return error
	_, err = api.IntermediateRoots(context.Background(), common.Hash{42}, nil)
	if err == nil {
		t.Fatal("want error for non-existent block, have none")
	}
	wantErr := fmt.Sprintf("block %#x not found", common.Hash{42})
	if err.Error() != wantErr {
		t.Errorf("error mismatch, want '%s', have '%v'", wantErr, err)
	}
}

func TestStandardTraceBadBlockToFile(t *testing.T) {
	var (
		key, _  = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		address = crypto.PubkeyToAddress(key.PublicKey)
		funds   = big.NewInt(1000000000000000)

		aa     = common.HexToAddress("0x7217d81b76bdd8707601e959454e3d776aee5f43")
		aaCode = []byte{byte(vm.PUSH1), 0x00, byte(vm.POP)}

		bb     = common.HexToAddress("0x7217d81b76bdd8707601e959454e3d776aee5f44")
		bbCode = []byte{byte(vm.PUSH2), 0x00, 0x01, byte(vm.POP)}
	)

	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			address: {Balance: funds},
			aa: {
				Code:    aaCode,
				Nonce:   1,
				Balance: big.NewInt(0),
			},
			bb: {
				Code:    bbCode,
				Nonce:   1,
				Balance: big.NewInt(0),
			},
		},
	}
	txHashes := make([]common.Hash, 0, 2)
	backend := newTestBackend(t, 1, genesis, func(i int, b *core.BlockGen) {
		b.SetCoinbase(common.Address{1})
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    0,
			To:       &aa,
			Value:    big.NewInt(0),
			Gas:      50000,
			GasPrice: b.BaseFee(),
			Data:     nil,
		}), types.HomesteadSigner{}, key)
		b.AddTx(tx)
		txHashes = append(txHashes, tx.Hash())

		tx, _ = types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce:    1,
			To:       &bb,
			Value:    big.NewInt(1),
			Gas:      100000,
			GasPrice: b.BaseFee(),
			Data:     nil,
		}), types.HomesteadSigner{}, key)
		b.AddTx(tx)
		txHashes = append(txHashes, tx.Hash())
	})
	defer backend.teardown()

	// Write the block as a bad block
	block := backend.chain.GetBlockByNumber(1)
	rawdb.WriteBadBlock(backend.chaindb, block)

	var testSuite = []struct {
		config *StdTraceConfig
		want   []string
	}{
		{
			// All txs traced
			config: nil,
			want: []string{
				`{"pc":0,"op":96,"gas":"0x7148","gasCost":"0x3","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"PUSH1"}
{"pc":2,"op":80,"gas":"0x7145","gasCost":"0x2","memSize":0,"stack":["0x0"],"depth":1,"refund":0,"opName":"POP"}
{"pc":3,"op":0,"gas":"0x7143","gasCost":"0x0","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"STOP"}
{"output":"","gasUsed":"0x5"}
`,
				`{"pc":0,"op":97,"gas":"0x13498","gasCost":"0x3","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"PUSH2"}
{"pc":3,"op":80,"gas":"0x13495","gasCost":"0x2","memSize":0,"stack":["0x1"],"depth":1,"refund":0,"opName":"POP"}
{"pc":4,"op":0,"gas":"0x13493","gasCost":"0x0","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"STOP"}
{"output":"","gasUsed":"0x5"}
`,
			},
		},
		{
			// Specific tx traced
			config: &StdTraceConfig{TxHash: txHashes[1]},
			want: []string{
				`{"pc":0,"op":97,"gas":"0x13498","gasCost":"0x3","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"PUSH2"}
{"pc":3,"op":80,"gas":"0x13495","gasCost":"0x2","memSize":0,"stack":["0x1"],"depth":1,"refund":0,"opName":"POP"}
{"pc":4,"op":0,"gas":"0x13493","gasCost":"0x0","memSize":0,"stack":[],"depth":1,"refund":0,"opName":"STOP"}
{"output":"","gasUsed":"0x5"}
`,
			},
		},
	}

	api := NewAPI(backend)
	for i, tc := range testSuite {
		txTraces, err := api.StandardTraceBadBlockToFile(context.Background(), block.Hash(), tc.config)
		if err != nil {
			t.Fatalf("test %d: unexpected error %v", i, err)
		}
		if len(txTraces) != len(tc.want) {
			t.Fatalf("test %d: file count mismatch, have %d, want %d", i, len(txTraces), len(tc.want))
		}
		for j, traceFileName := range txTraces {
			defer os.Remove(traceFileName)
			traceReceived, err := os.ReadFile(traceFileName)
			if err != nil {
				t.Fatalf("test %d: could not read trace file: %v", i, err)
			}
			if tc.want[j] != string(traceReceived) {
				t.Fatalf("test %d, trace %d: result mismatch\nhave:\n%s\nwant:\n%s", i, j, string(traceReceived), tc.want[j])
			}
		}
	}

	// Non-existent bad block
	_, err := api.StandardTraceBadBlockToFile(context.Background(), common.Hash{42}, nil)
	if err == nil {
		t.Fatal("want error for non-existent bad block, have none")
	}
}

// TestTraceCallDefaultsToLatest verifies that debug_traceCall defaults the
// optional block parameter to "latest" over the RPC interface.
func TestTraceCallDefaultsToLatest(t *testing.T) {
	t.Parallel()

	accounts := newAccounts(2)
	genesis := &core.Genesis{
		Config: params.TestChainConfig,
		Alloc: types.GenesisAlloc{
			accounts[0].addr: {Balance: big.NewInt(params.Ether)},
			accounts[1].addr: {Balance: big.NewInt(params.Ether)},
		},
	}
	backend := newTestBackend(t, 2, genesis, func(i int, b *core.BlockGen) {})
	defer backend.teardown()

	srv := rpc.NewServer()
	if err := srv.RegisterName("debug", NewAPI(backend)); err != nil {
		t.Fatal(err)
	}
	client := rpc.DialInProc(srv)
	defer client.Close()

	args := ethapi.TransactionArgs{
		From:  &accounts[0].addr,
		To:    &accounts[1].addr,
		Value: (*hexutil.Big)(big.NewInt(1000)),
	}
	var omitted, latest json.RawMessage
	if err := client.Call(&omitted, "debug_traceCall", args); err != nil {
		t.Fatalf("traceCall with omitted block: unexpected error: %v", err)
	}
	if err := client.Call(&latest, "debug_traceCall", args, "latest"); err != nil {
		t.Fatalf("traceCall with explicit latest: unexpected error: %v", err)
	}
	if !bytes.Equal(omitted, latest) {
		t.Errorf("omitted-block result %s != latest result %s", omitted, latest)
	}
}

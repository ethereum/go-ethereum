// Copyright 2022 The go-ethereum Authors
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
	"errors"
	"maps"
	"math/big"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
)

var (
	// Test chain configurations
	testTxPoolConfig  legacypool.Config
	ethashChainConfig *params.ChainConfig
	cliqueChainConfig *params.ChainConfig

	// Test accounts
	testBankKey, _  = crypto.GenerateKey()
	testBankAddress = crypto.PubkeyToAddress(testBankKey.PublicKey)
	testBankFunds   = big.NewInt(1000000000000000000)

	testUserKey, _  = crypto.GenerateKey()
	testUserAddress = crypto.PubkeyToAddress(testUserKey.PublicKey)

	// Test transactions
	pendingTxs []*types.Transaction
	newTxs     []*types.Transaction

	testConfig = Config{
		PendingFeeRecipient: testBankAddress,
		Recommit:            time.Second,
		GasCeil:             params.GenesisGasLimit,
	}
)

func init() {
	testTxPoolConfig = legacypool.DefaultConfig
	testTxPoolConfig.Journal = ""
	ethashChainConfig = new(params.ChainConfig)
	*ethashChainConfig = *params.TestChainConfig
	cliqueChainConfig = new(params.ChainConfig)
	*cliqueChainConfig = *params.TestChainConfig
	cliqueChainConfig.Clique = &params.CliqueConfig{
		Period: 10,
		Epoch:  30000,
	}

	signer := types.LatestSigner(params.TestChainConfig)
	tx1 := types.MustSignNewTx(testBankKey, signer, &types.AccessListTx{
		ChainID:  params.TestChainConfig.ChainID,
		Nonce:    0,
		To:       &testUserAddress,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: big.NewInt(params.InitialBaseFee),
	})
	pendingTxs = append(pendingTxs, tx1)

	tx2 := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce:    1,
		To:       &testUserAddress,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: big.NewInt(params.InitialBaseFee),
	})
	newTxs = append(newTxs, tx2)
}

// testWorkerBackend implements worker.Backend interfaces and wraps all information needed during the testing.
type testWorkerBackend struct {
	db      ethdb.Database
	txPool  *txpool.TxPool
	chain   *core.BlockChain
	genesis *core.Genesis
}

func newTestWorkerBackend(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, db ethdb.Database, n int) *testWorkerBackend {
	var gspec = &core.Genesis{
		Config: chainConfig,
		Alloc:  types.GenesisAlloc{testBankAddress: {Balance: testBankFunds}},
	}
	// The forks with system calls need their contracts from genesis.
	maps.Copy(gspec.Alloc, core.SystemContractAllocs())
	switch e := engine.(type) {
	case *clique.Clique:
		gspec.ExtraData = make([]byte, 32+common.AddressLength+crypto.SignatureLength)
		copy(gspec.ExtraData[32:32+common.AddressLength], testBankAddress.Bytes())
		e.Authorize(testBankAddress)
	case *ethash.Ethash:
	case *beacon.Beacon:
	default:
		t.Fatalf("unexpected consensus engine type: %T", engine)
	}
	chain, err := core.NewBlockChain(db, gspec, engine, &core.BlockChainConfig{ArchiveMode: true})
	if err != nil {
		t.Fatalf("core.NewBlockChain failed: %v", err)
	}
	pool := legacypool.New(testTxPoolConfig, chain)
	txpool, _ := txpool.New(testTxPoolConfig.PriceLimit, chain, []txpool.SubPool{pool})

	return &testWorkerBackend{
		db:      db,
		chain:   chain,
		txPool:  txpool,
		genesis: gspec,
	}
}

func (b *testWorkerBackend) BlockChain() *core.BlockChain { return b.chain }
func (b *testWorkerBackend) TxPool() *txpool.TxPool       { return b.txPool }

func newTestWorker(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, db ethdb.Database, blocks int) (*Miner, *testWorkerBackend) {
	backend := newTestWorkerBackend(t, chainConfig, engine, db, blocks)
	backend.txPool.Add(pendingTxs, true)
	w := New(backend, testConfig, engine)
	return w, backend
}

func TestBuildPayload(t *testing.T) {
	var (
		db        = rawdb.NewMemoryDatabase()
		recipient = common.HexToAddress("0xdeadbeef")
	)
	w, b := newTestWorker(t, params.TestChainConfig, ethash.NewFaker(), db, 0)

	timestamp := uint64(time.Now().Unix())
	args := &BuildPayloadArgs{
		Parent:       b.chain.CurrentBlock().Hash(),
		Timestamp:    timestamp,
		Random:       common.Hash{},
		FeeRecipient: recipient,
	}
	payload, err := w.buildPayload(context.Background(), args, false)
	if err != nil {
		t.Fatalf("Failed to build payload %v", err)
	}
	verify := func(outer *engine.ExecutionPayloadEnvelope, txs int) {
		payload := outer.ExecutionPayload
		if payload.ParentHash != b.chain.CurrentBlock().Hash() {
			t.Fatal("Unexpected parent hash")
		}
		if payload.Random != (common.Hash{}) {
			t.Fatal("Unexpected random value")
		}
		if payload.Timestamp != timestamp {
			t.Fatal("Unexpected timestamp")
		}
		if payload.FeeRecipient != recipient {
			t.Fatal("Unexpected fee recipient")
		}
		if len(payload.Transactions) != txs {
			t.Fatal("Unexpected transaction set")
		}
	}
	empty := payload.ResolveEmpty()
	verify(empty, 0)

	full := payload.ResolveFull()
	verify(full, len(pendingTxs))

	// Ensure resolve can be called multiple times and the
	// result should be unchanged
	dataOne := payload.Resolve()
	dataTwo := payload.Resolve()
	if !reflect.DeepEqual(dataOne, dataTwo) {
		t.Fatal("Unexpected payload data")
	}
}

// gateEngine holds one call of Prepare (before a build's fill) or Finalize (in
// its seal) until the test opens the gate.
type gateEngine struct {
	consensus.Engine
	prepares, finalizes atomic.Int32 // calls so far
	holdPrepare         int32        // the Prepare call that waits, if not 0
	holdFinalize        int32        // the Finalize call that waits, if not 0
	fail                bool         // the held Prepare fails
	open                chan struct{}
}

func (e *gateEngine) Prepare(chain consensus.ChainHeaderReader, header *types.Header) error {
	if e.prepares.Add(1) == e.holdPrepare {
		<-e.open
		if e.fail {
			return errors.New("prepare failed")
		}
	}
	return e.Engine.Prepare(chain, header)
}

func (e *gateEngine) Finalize(chain consensus.ChainHeaderReader, header *types.Header, state vm.StateDB, body *types.Body) {
	if e.finalizes.Add(1) == e.holdFinalize {
		<-e.open
	}
	e.Engine.Finalize(chain, header, state, body)
}

// gatePool holds the fill when it pulls up one transaction, until the test opens
// the gate.
type gatePool struct {
	*legacypool.LegacyPool
	hold common.Hash
	open chan struct{}
}

func (p *gatePool) Pending(filter txpool.PendingFilter) (map[common.Address][]*txpool.LazyTransaction, int) {
	pending, n := p.LegacyPool.Pending(filter)
	for _, txs := range pending {
		for _, ltx := range txs {
			if ltx.Hash == p.hold {
				ltx.Tx, ltx.Pool = nil, p
			}
		}
	}
	return pending, n
}

func (p *gatePool) Get(hash common.Hash) *types.Transaction {
	if hash == p.hold {
		<-p.open
	}
	return p.LegacyPool.Get(hash)
}

// TestResolveBuildInFlight checks what Resolve delivers while a full build is in
// flight: what the build committed before the call, if it seals in time and pays
// more than the full block at hand.
func TestResolveBuildInFlight(t *testing.T) {
	core.SenderCacher() // start its workers outside the bubbles, where blocks are imported
	tests := []struct {
		name     string
		finalize bool          // the build waits in its seal, not before its fill
		fill     bool          // the build waits in its fill, before its second transaction, past its recommit timer
		build    int32         // which full build waits, from 1
		fail     bool          // the build fails at the gate
		after    bool          // the gate opens only after Resolve returns
		arrive   bool          // a transaction arrives after the first full build
		full     bool          // resolve with ResolveFull
		built    bool          // a full build's block is delivered
		txs      int           // transactions delivered
		wait     time.Duration // time Resolve takes
	}{
		{name: "before the fill", build: 1, built: true, txs: 0},
		{name: "in the fill", fill: true, built: true, txs: 1, wait: resolveWait * 3 / 4},
		{name: "in the seal", finalize: true, build: 1, built: true, txs: 1},
		{name: "seal too late", finalize: true, build: 1, after: true, txs: 0, wait: resolveWait},
		{name: "build fails", build: 1, fail: true, txs: 0},
		{name: "a later build pays more", finalize: true, build: 2, arrive: true, built: true, txs: 2},
		{name: "a later build pays less", build: 2, built: true, txs: 1},
		{name: "a later build fails", build: 2, fail: true, built: true, txs: 1},
		{name: "a later build seals too late", finalize: true, build: 2, arrive: true, after: true, built: true, txs: 1, wait: resolveWait},
		{name: "ResolveFull after a failed build", build: 1, fail: true, full: true, built: true, txs: 1, wait: testConfig.Recommit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					config = params.AllDevChainProtocolChanges
					err    error
				)
				w, b := newTestWorker(t, config, beacon.New(ethash.NewFaker()), rawdb.NewMemoryDatabase(), 0)
				t.Cleanup(b.chain.Stop)
				t.Cleanup(func() { b.txPool.Close() })

				// The empty block takes the first call of each.
				gate := &gateEngine{Engine: w.engine, fail: tt.fail, open: make(chan struct{})}
				openGate := sync.OnceFunc(func() { close(gate.open) })
				t.Cleanup(openGate)
				switch {
				case tt.finalize:
					gate.holdFinalize = tt.build + 1
				case !tt.fill:
					gate.holdPrepare = tt.build + 1
				}
				w.engine = gate

				// Transfers to an existing account; in the fill, the second is held
				// while the fill pulls it up from the pool.
				signer := types.LatestSigner(config)
				transfer := func(nonce uint64) *types.Transaction {
					return types.MustSignNewTx(testBankKey, signer, &types.DynamicFeeTx{
						ChainID:   config.ChainID,
						Nonce:     nonce,
						To:        &testBankAddress,
						Value:     big.NewInt(1000),
						Gas:       params.TxGas,
						GasTipCap: big.NewInt(params.GWei),
						GasFeeCap: big.NewInt(params.InitialBaseFee + params.GWei),
					})
				}
				txs := []*types.Transaction{transfer(0)}
				pool := &gatePool{LegacyPool: legacypool.New(testTxPoolConfig, b.chain), open: gate.open}
				if tt.fill {
					txs = append(txs, transfer(1))
					pool.hold = txs[1].Hash()
				}
				w.txpool, err = txpool.New(testTxPoolConfig.PriceLimit, b.chain, []txpool.SubPool{pool})
				if err != nil {
					t.Fatalf("Failed to create pool: %v", err)
				}
				t.Cleanup(func() { w.txpool.Close() })
				for i, err := range w.txpool.Add(txs, true) {
					if err != nil {
						t.Fatalf("Failed to add transaction %d: %v", i, err)
					}
				}
				slot := uint64(1)
				payload, err := w.buildPayload(context.Background(), &BuildPayloadArgs{
					Parent:       b.chain.CurrentBlock().Hash(),
					Timestamp:    uint64(time.Now().Unix()),
					FeeRecipient: testUserAddress,
					Withdrawals:  []*types.Withdrawal{},
					BeaconRoot:   &common.Hash{},
					SlotNum:      &slot,
				}, false)
				if err != nil {
					t.Fatalf("Failed to build payload: %v", err)
				}
				for i := range tt.build - 1 {
					synctest.Wait() // the build is sealed, the next waits for the recommit timer
					if tt.arrive && i == 0 {
						if err := w.txpool.Add([]*types.Transaction{transfer(1)}, true)[0]; err != nil {
							t.Fatalf("Failed to add the arriving transaction: %v", err)
						}
					}
					time.Sleep(testConfig.Recommit)
				}
				synctest.Wait() // the build waits at the gate
				if tt.fill {
					time.Sleep(testConfig.Recommit - resolveWait/2) // Resolve comes before the fill's recommit timer
				}

				// Two callers at once get the same block at the same time.
				start := time.Now()
				resolved := make(chan *engine.ExecutionPayloadEnvelope, 2)
				for range 2 {
					go func() {
						if tt.full {
							resolved <- payload.ResolveFull()
						} else {
							resolved <- payload.Resolve()
						}
					}()
				}
				if !tt.after {
					synctest.Wait()
					if tt.fill {
						time.Sleep(resolveWait * 3 / 4) // the recommit timer fires first
					}
					if len(resolved) != 0 {
						t.Fatal("Resolve returned before the build in flight ended")
					}
					openGate()
				}
				got := <-resolved
				if got == nil {
					t.Fatal("Resolve returned no payload")
				}
				if wait := time.Since(start); wait != tt.wait {
					t.Errorf("Resolve took %v, want %v", wait, tt.wait)
				}
				if other := <-resolved; !reflect.DeepEqual(other, got) || time.Since(start) != tt.wait {
					t.Errorf("Second caller got another payload or took %v, want the same after %v", time.Since(start), tt.wait)
				}
				if built := payload.full != nil; built != tt.built {
					t.Errorf("Full build delivered: %v, want %v", built, tt.built)
				} else if built {
					chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), b.genesis, beacon.New(ethash.NewFaker()), nil)
					if err != nil {
						t.Fatalf("Failed to create chain: %v", err)
					}
					if _, err := chain.InsertChain(types.Blocks{payload.full}); err != nil {
						t.Errorf("Delivered block doesn't import: %v", err)
					}
					chain.Stop()
				}
				openGate()
				if n := len(got.ExecutionPayload.Transactions); n != tt.txs {
					t.Fatalf("Resolved %d transactions, want %d", n, tt.txs)
				}
				// A stopped fill tries no further transaction.
				if _, _, reverted, _ := payload.FullBlockAndReceipts(); len(reverted) != 0 {
					t.Errorf("Tried and left out %d transactions, want none", len(reverted))
				}
				// A block without transactions must equal the empty one.
				if tt.txs == 0 && got.ExecutionPayload.BlockHash != payload.ResolveEmpty().ExecutionPayload.BlockHash {
					t.Errorf("Resolved block %x, want the empty block", got.ExecutionPayload.BlockHash)
				}
				synctest.Wait() // the build in flight has ended
				if again := payload.Resolve(); !reflect.DeepEqual(again, got) {
					t.Errorf("Second Resolve delivered block %x, want %x", again.ExecutionPayload.BlockHash, got.ExecutionPayload.BlockHash)
				}
			})
		})
	}
}

func TestPayloadId(t *testing.T) {
	t.Parallel()
	ids := make(map[string]int)
	for i, tt := range []*BuildPayloadArgs{
		{
			Parent:       common.Hash{1},
			Timestamp:    1,
			Random:       common.Hash{0x1},
			FeeRecipient: common.Address{0x1},
		},
		// Different parent
		{
			Parent:       common.Hash{2},
			Timestamp:    1,
			Random:       common.Hash{0x1},
			FeeRecipient: common.Address{0x1},
		},
		// Different timestamp
		{
			Parent:       common.Hash{2},
			Timestamp:    2,
			Random:       common.Hash{0x1},
			FeeRecipient: common.Address{0x1},
		},
		// Different Random
		{
			Parent:       common.Hash{2},
			Timestamp:    2,
			Random:       common.Hash{0x2},
			FeeRecipient: common.Address{0x1},
		},
		// Different fee-recipient
		{
			Parent:       common.Hash{2},
			Timestamp:    2,
			Random:       common.Hash{0x2},
			FeeRecipient: common.Address{0x2},
		},
		// Different withdrawals (non-empty)
		{
			Parent:       common.Hash{2},
			Timestamp:    2,
			Random:       common.Hash{0x2},
			FeeRecipient: common.Address{0x2},
			Withdrawals: []*types.Withdrawal{
				{
					Index:     0,
					Validator: 0,
					Address:   common.Address{},
					Amount:    0,
				},
			},
		},
		// Different withdrawals (non-empty)
		{
			Parent:       common.Hash{2},
			Timestamp:    2,
			Random:       common.Hash{0x2},
			FeeRecipient: common.Address{0x2},
			Withdrawals: []*types.Withdrawal{
				{
					Index:     2,
					Validator: 0,
					Address:   common.Address{},
					Amount:    0,
				},
			},
		},
	} {
		id := tt.Id().String()
		if prev, exists := ids[id]; exists {
			t.Errorf("ID collision, case %d and case %d: id %v", prev, i, id)
		}
		ids[id] = i
	}
}

func TestReceiptBlockHash(t *testing.T) {
	w, b := newTestWorker(t, params.TestChainConfig, ethash.NewFaker(), rawdb.NewMemoryDatabase(), 0)
	defer b.chain.Stop()
	defer b.txPool.Close()

	// A contract creation whose init code emits a log: PUSH1 0, PUSH1 0, LOG0, STOP.
	tx := types.MustSignNewTx(testBankKey, types.LatestSigner(params.TestChainConfig), &types.LegacyTx{
		Nonce:    1,
		Gas:      100_000,
		GasPrice: big.NewInt(params.InitialBaseFee),
		Data:     common.FromHex("0x60006000a000"),
	})
	head := b.chain.CurrentBlock()
	res := w.generateWork(context.Background(), &generateParams{
		timestamp:      head.Time + 1,
		parentHash:     head.Hash(),
		coinbase:       testUserAddress,
		forceOverrides: true,
		overrideTxs:    []*types.Transaction{pendingTxs[0], tx},
	}, false)
	if res.err != nil {
		t.Fatalf("Failed to build block: %v", res.err)
	}
	if len(res.receipts) != 2 || len(res.receipts[1].Logs) != 1 {
		t.Fatalf("Unexpected receipts: %d, want 2 with a log in the second", len(res.receipts))
	}
	hash := res.block.Hash()
	for i, receipt := range res.receipts {
		if receipt.BlockHash != hash {
			t.Errorf("Receipt %d: block hash %x, want %x", i, receipt.BlockHash, hash)
		}
		for j, l := range receipt.Logs {
			if l.BlockHash != hash {
				t.Errorf("Receipt %d, log %d: block hash %x, want %x", i, j, l.BlockHash, hash)
			}
		}
	}
}

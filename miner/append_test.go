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
	"crypto/ecdsa"
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

// appendTest is a miner on a merged chain whose payloads add new transactions
// every few milliseconds and aren't re-created during a test. Most tests drive a
// payload's re-creations and additions themselves, as buildPayload's loop would.
type appendTest struct {
	t      *testing.T
	miner  *Miner
	chain  *core.BlockChain
	pool   *txpool.TxPool
	signer types.Signer
	args   *BuildPayloadArgs

	missed   map[common.Hash]struct{} // what only a re-creation can take, so far
	recreate bool                     // whether the latest addition calls for a re-creation
}

// drainAddress holds code that sends the balance of the account running it to
// the zero address: an account delegated to it (EIP-7702) is emptied by a call.
var drainAddress = common.Address{0xd4}

// newAppendTest returns a test miner on a chain with every fork to Osaka, as
// configure changes it, whose genesis also has accounts.
func newAppendTest(t *testing.T, configure func(*params.ChainConfig), accounts ...types.GenesisAlloc) *appendTest {
	config := *params.MergedTestChainConfig
	if configure != nil {
		configure(&config)
	}
	alloc := core.SystemContractAllocs()
	alloc[testBankAddress] = types.Account{Balance: testBankFunds}
	alloc[testUserAddress] = types.Account{Balance: testBankFunds}
	alloc[drainAddress] = types.Account{Code: common.FromHex("0x5f5f5f5f475f5af100")} // CALL(GAS, 0, SELFBALANCE, 0, 0, 0, 0)
	for _, add := range accounts {
		maps.Copy(alloc, add)
	}
	gspec := &core.Genesis{Config: &config, Alloc: alloc, GasLimit: 30_000_000, Difficulty: common.Big0, BaseFee: big.NewInt(params.InitialBaseFee)}
	chainConfig := &core.BlockChainConfig{ArchiveMode: true}
	if config.PBTTime != nil {
		chainConfig = core.DefaultConfig().WithStateScheme(rawdb.PathScheme) // the tree needs path mode
	}
	beaconEngine := beacon.New(ethash.NewFaker())
	chain, err := core.NewBlockChain(rawdb.NewMemoryDatabase(), gspec, beaconEngine, chainConfig)
	if err != nil {
		t.Fatalf("core.NewBlockChain failed: %v", err)
	}
	legacy := legacypool.New(testTxPoolConfig, chain)
	pool, err := txpool.New(testTxPoolConfig.PriceLimit, chain, []txpool.SubPool{legacy})
	if err != nil {
		t.Fatalf("txpool.New failed: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		chain.Stop()
	})
	backend := &testWorkerBackend{chain: chain, txPool: pool, genesis: gspec}
	miner := New(backend, Config{
		GasCeil:        30_000_000,
		GasPrice:       big.NewInt(1),
		Recommit:       time.Hour,
		AppendInterval: 5 * time.Millisecond,
	}, beaconEngine)

	head := chain.CurrentBlock()
	slot := uint64(1)
	return &appendTest{
		t:      t,
		miner:  miner,
		chain:  chain,
		pool:   pool,
		signer: types.LatestSigner(&config),
		args: &BuildPayloadArgs{
			Parent:       head.Hash(),
			Timestamp:    head.Time + 12,
			FeeRecipient: common.Address{0xfe},
			Random:       common.Hash{0x01},
			Withdrawals:  types.Withdrawals{{Index: 0, Validator: 1, Address: common.Address{0xaa}, Amount: 1000}},
			BeaconRoot:   &common.Hash{0x02},
			SlotNum:      &slot,
		},
		missed: make(map[common.Hash]struct{}),
	}
}

// params returns the parameters of the payload's full builds.
func (at *appendTest) params() *generateParams {
	return &generateParams{
		timestamp:   at.args.Timestamp,
		forceTime:   true,
		parentHash:  at.args.Parent,
		coinbase:    at.args.FeeRecipient,
		random:      at.args.Random,
		withdrawals: at.args.Withdrawals,
		beaconRoot:  at.args.BeaconRoot,
		slotNum:     at.args.SlotNum,
	}
}

// rebuild builds the payload's block afresh from the pool, as buildPayload does
// first and for what can't be added, and returns the environment to add to.
func (at *appendTest) rebuild(payload *Payload, open *environment) *environment {
	return at.miner.runOpenBuildIteration(context.Background(), time.Now(), 0, payload, at.params(), open)
}

// append adds the pool's new transactions to open, as buildPayload does every
// append interval, and returns the environment to add to next.
func (at *appendTest) append(payload *Payload, open *environment) *environment {
	open, at.recreate = at.miner.runAppendIteration(context.Background(), time.Now(), time.Minute, payload, at.params(), open, at.missed)
	return open
}

// holds checks that the payload's block holds exactly want, in this order, and
// returns it with its receipts and the transactions tried and left out.
func (at *appendTest) holds(payload *Payload, want ...*types.Transaction) (*types.Block, []*types.Receipt, []*types.Transaction) {
	at.t.Helper()
	payload.lock.Lock()
	defer payload.lock.Unlock()

	if payload.full == nil {
		at.t.Fatalf("Payload has no block, want %d transactions", len(want))
	}
	have := payload.full.Transactions()
	same := len(have) == len(want)
	for i := 0; same && i < len(want); i++ {
		same = have[i].Hash() == want[i].Hash()
	}
	if !same {
		at.t.Fatalf("Block holds %d transactions %v, want %d", len(have), have, len(want))
	}
	return payload.full, payload.fullReceipts, payload.fullRevertedTxs
}

// tx signs a transaction of key's account with the given nonce: a contract
// creation whose init code emits a log (PUSH1 0, PUSH1 0, LOG0, STOP), with tip
// gwei of tip.
func (at *appendTest) tx(key, nonce, tip uint64) *types.Transaction {
	return types.MustSignNewTx(at.key(key), at.signer, &types.DynamicFeeTx{
		ChainID:   at.signer.ChainID(),
		Nonce:     nonce,
		GasTipCap: new(big.Int).SetUint64(tip * params.GWei),
		GasFeeCap: new(big.Int).SetUint64((tip + 10) * params.GWei),
		Gas:       1_000_000,
		Data:      common.FromHex("0x60006000a000"),
	})
}

// burn signs a transaction of key's account that uses all of its gas: a contract
// creation whose init code is an invalid instruction.
func (at *appendTest) burn(key, nonce, tip, gas uint64) *types.Transaction {
	return types.MustSignNewTx(at.key(key), at.signer, &types.DynamicFeeTx{
		ChainID:   at.signer.ChainID(),
		Nonce:     nonce,
		GasTipCap: new(big.Int).SetUint64(tip * params.GWei),
		GasFeeCap: new(big.Int).SetUint64((tip + 10) * params.GWei),
		Gas:       gas,
		Data:      common.FromHex("0xfe"),
	})
}

// transfer signs a transaction of key's account that sends 1 gwei to to.
func (at *appendTest) transfer(key, nonce uint64, to common.Address) *types.Transaction {
	return types.MustSignNewTx(at.key(key), at.signer, &types.DynamicFeeTx{
		ChainID:   at.signer.ChainID(),
		Nonce:     nonce,
		To:        &to,
		Value:     big.NewInt(params.GWei),
		GasTipCap: big.NewInt(2 * params.GWei),
		GasFeeCap: big.NewInt(12 * params.GWei),
		Gas:       1_000_000,
	})
}

// call signs a transaction of key's account that calls to with data, or creates
// a contract with data as its init code if to is nil.
func (at *appendTest) call(key, nonce uint64, to *common.Address, data []byte) *types.Transaction {
	return types.MustSignNewTx(at.key(key), at.signer, &types.DynamicFeeTx{
		ChainID:   at.signer.ChainID(),
		Nonce:     nonce,
		To:        to,
		GasTipCap: big.NewInt(2 * params.GWei),
		GasFeeCap: big.NewInt(12 * params.GWei),
		Gas:       1_000_000,
		Data:      data,
	})
}

// withdrawalRequest signs a transaction of the user's account with the given
// nonce that queues a withdrawal request (EIP-7002), which the seal takes out of
// the queue into the block's requests.
func (at *appendTest) withdrawalRequest(nonce uint64) *types.Transaction {
	return types.MustSignNewTx(testUserKey, at.signer, &types.DynamicFeeTx{
		ChainID:   at.signer.ChainID(),
		Nonce:     nonce,
		To:        &params.WithdrawalQueueAddress,
		GasTipCap: big.NewInt(3 * params.GWei),
		GasFeeCap: big.NewInt(13 * params.GWei),
		Gas:       2_000_000,
		Value:     big.NewInt(params.GWei),
		Data:      common.FromHex("b917cfdc0d25b72d55cf94db328e1629b7f4fde2c30cdacf873b664416f76a0c7f7cc50c9f72a3cb84be88144cde91250000000000000d80"),
	})
}

// key returns the bank's key for 0, the user's otherwise.
func (at *appendTest) key(key uint64) *ecdsa.PrivateKey {
	if key == 0 {
		return testBankKey
	}
	return testUserKey
}

func (at *appendTest) add(txs ...*types.Transaction) {
	at.t.Helper()
	for i, err := range at.pool.Add(txs, true) {
		if err != nil {
			at.t.Fatalf("Failed to add transaction %d: %v", i, err)
		}
	}
}

// checkFresh checks that block equals the block built afresh from the same
// transactions in the same order, and checks its receipts with checkReceipts.
func (at *appendTest) checkFresh(block *types.Block, receipts []*types.Receipt) {
	at.t.Helper()
	params := at.params()
	params.forceOverrides = true
	params.overrideTxs = block.Transactions()
	fresh := at.miner.generateWork(context.Background(), params, false)
	if fresh.err != nil {
		at.t.Fatalf("Failed to build the block afresh: %v", fresh.err)
	}
	if have, want := block.Header(), fresh.block.Header(); have.Hash() != want.Hash() {
		at.t.Errorf("Block differs from the one built afresh: root %x/%x, receipts %x/%x, gas %d/%d, requests %v/%v, access list %v/%v",
			have.Root, want.Root, have.ReceiptHash, want.ReceiptHash, have.GasUsed, want.GasUsed,
			have.RequestsHash, want.RequestsHash, have.BlockAccessListHash, want.BlockAccessListHash)
	}
	at.checkReceipts("Block", block, receipts)
}

// receiptsJSON returns receipts with all their fields and their logs', to
// compare them before and after a later block's seal.
func receiptsJSON(t *testing.T, receipts []*types.Receipt) string {
	t.Helper()
	enc, err := json.Marshal(receipts)
	if err != nil {
		t.Fatalf("Failed to encode receipts: %v", err)
	}
	return string(enc)
}

// checkReceipts checks that the receipts of block, their logs among them,
// derive its receipt root.
func (at *appendTest) checkReceipts(name string, block *types.Block, receipts []*types.Receipt) {
	at.t.Helper()
	if have, want := types.DeriveSha(types.Receipts(receipts), trie.NewStackTrie(nil)), block.ReceiptHash(); have != want {
		at.t.Errorf("%s's receipts: root %x, want %x", name, have, want)
	}
}

// TestAppendPayload checks that transactions arriving after a payload's block
// was built reach the block, that each block equals the block built afresh from
// its transactions, and that sealing a later block leaves an earlier one
// unchanged. Each seal processes the block's withdrawal, whose recipient a
// transaction pays too, and a withdrawal request: each must count once in each
// block.
func TestAppendPayload(t *testing.T) {
	t.Run("osaka", func(t *testing.T) { testAppendPayload(t, nil) })
	t.Run("amsterdam", func(t *testing.T) {
		testAppendPayload(t, func(config *params.ChainConfig) { config.AmsterdamTime = new(uint64) })
	})
}

func testAppendPayload(t *testing.T, configure func(*params.ChainConfig)) {
	at := newAppendTest(t, configure)
	payload := newPayload(nil, nil, nil, engine.PayloadID{})
	first := at.tx(0, 0, 2)
	at.add(first)
	open := at.rebuild(payload, nil)
	firstBlock, firstReceipts, _ := at.holds(payload, first)
	at.checkFresh(firstBlock, firstReceipts)
	firstJSON := receiptsJSON(t, firstReceipts)

	// The pool's replacement of the block's first transaction isn't tried.
	request, transfer := at.withdrawalRequest(0), at.transfer(0, 1, at.args.Withdrawals[0].Address)
	at.add(at.tx(0, 0, 4), request, transfer)
	open = at.append(payload, open)
	secondBlock, secondReceipts, _ := at.holds(payload, first, request, transfer)
	if secondReceipts[1].Status != types.ReceiptStatusSuccessful {
		t.Fatalf("Withdrawal request failed")
	}
	at.checkFresh(secondBlock, secondReceipts)
	secondJSON := receiptsJSON(t, secondReceipts)

	last := at.tx(0, 2, 2)
	at.add(last)
	at.append(payload, open)
	block, receipts, reverted := at.holds(payload, first, request, transfer, last)
	at.checkFresh(block, receipts)
	if len(reverted) != 0 {
		t.Errorf("Block left out %d transactions, want none", len(reverted))
	}
	// Sealing a later block must not change an earlier one's receipts.
	at.checkReceipts("First block", firstBlock, firstReceipts)
	at.checkReceipts("Second block", secondBlock, secondReceipts)
	if receiptsJSON(t, firstReceipts) != firstJSON || receiptsJSON(t, secondReceipts) != secondJSON {
		t.Errorf("Sealing a later block changed an earlier one's receipts")
	}
	if _, err := at.chain.InsertChain(types.Blocks{block}); err != nil {
		t.Fatalf("Failed to import the block: %v", err)
	}
}

// TestAppendPayloadFailed checks that a failure below the sender's nonce in the
// block (here at the nonce a delegation used, EIP-7702) lets the sender go on,
// and that a failure at the sender's nonce holds back its replacement.
func TestAppendPayloadFailed(t *testing.T) {
	t.Run("replaced", func(t *testing.T) {
		at, payload, open, delegation, stale := newFailedTest(t, common.Address{0xc0, 0xde})
		next := at.tx(1, 1, 5)
		at.add(at.tx(1, 0, 7), next)
		at.append(payload, open)
		_, _, reverted := at.holds(payload, delegation, next)
		if len(reverted) != 1 || reverted[0].Hash() != stale.Hash() {
			t.Fatalf("Block tried and left out %v, want the stale transaction once", reverted)
		}
	})
	t.Run("drained", func(t *testing.T) {
		at, payload, open, delegation, stale := newFailedTest(t, drainAddress)
		broke := at.tx(1, 1, 5)
		at.add(broke)
		open = at.append(payload, open)
		if at.recreate {
			t.Fatal("A failed transaction calls for a re-creation")
		}
		at.add(at.tx(1, 1, 7))
		open = at.append(payload, open)
		if !at.recreate {
			t.Fatal("A failed transaction's replacement calls for no re-creation")
		}
		at.holds(payload, delegation)
		if have := open.revertedTxs; len(have) != 2 || have[0].Hash() != stale.Hash() || have[1].Hash() != broke.Hash() {
			t.Fatalf("Block tried and left out %v, want the stale transaction and the next one once", have)
		}
	})
}

// newFailedTest returns a payload whose block delegates the user's account to
// target and calls it, and the block's open environment, after an addition
// tried a transaction of the user's at the nonce the delegation used.
func newFailedTest(t *testing.T, target common.Address) (*appendTest, *Payload, *environment, *types.Transaction, *types.Transaction) {
	at := newAppendTest(t, nil)
	payload := newPayload(nil, nil, nil, engine.PayloadID{})
	auth, err := types.SignSetCode(testUserKey, types.SetCodeAuthorization{
		ChainID: *uint256.MustFromBig(at.signer.ChainID()),
		Address: target,
		Nonce:   0,
	})
	if err != nil {
		t.Fatalf("Failed to sign the authorization: %v", err)
	}
	delegation := types.MustSignNewTx(testBankKey, at.signer, &types.SetCodeTx{
		ChainID:   uint256.MustFromBig(at.signer.ChainID()),
		Nonce:     0,
		GasTipCap: uint256.NewInt(2 * params.GWei),
		GasFeeCap: uint256.NewInt(12 * params.GWei),
		Gas:       200_000,
		To:        testUserAddress,
		AuthList:  []types.SetCodeAuthorization{auth},
	})
	at.add(delegation)
	open := at.rebuild(payload, nil)

	at.pool.Clear()
	stale := at.tx(1, 0, 5)
	at.add(stale)
	open = at.append(payload, open)
	if len(open.revertedTxs) != 1 {
		t.Fatalf("Block tried and left out %d transactions, want the stale one", len(open.revertedTxs))
	}
	return at, payload, open, delegation, stale
}

// TestDropIncluded checks that stale and failed nonces trim the pending lists
// without resolving the transactions, as the pool gives blob transactions, but
// not a nonce that failed before the block took an earlier one of its sender.
func TestDropIncluded(t *testing.T) {
	at := newAppendTest(t, nil)
	payload := newPayload(nil, nil, nil, engine.PayloadID{})
	at.add(at.tx(0, 0, 2))
	open := at.rebuild(payload, nil)
	open.revertedTxs = append(open.revertedTxs, at.tx(0, 1, 2), at.tx(0, 5, 2), at.tx(0, 3, 2), at.tx(0, 4, 2), at.tx(0, 0, 3))
	open.revertedIdx = append(open.revertedIdx, 0, 1, 1, 1, 1) // the first before the bank's transaction

	lazy := func(nonce uint64) *txpool.LazyTransaction {
		return &txpool.LazyTransaction{Hash: common.Hash{byte(nonce)}, Nonce: nonce}
	}
	pending := map[common.Address][]*txpool.LazyTransaction{
		testBankAddress: {lazy(0), lazy(1), lazy(2), lazy(3), lazy(4)},
		testUserAddress: {lazy(0)},
	}
	replacements := open.dropIncluded(pending)

	nonces := func(list []*txpool.LazyTransaction) (have []uint64) {
		for _, ltx := range list {
			have = append(have, ltx.Nonce)
		}
		return have
	}
	if want := []common.Hash{{0}, {3}, {4}}; !slices.Equal(replacements, want) { // the block can take 1 itself
		t.Errorf("Addition reports the replacements %x, want %x", replacements, want)
	}
	if have, want := nonces(pending[testBankAddress]), []uint64{1, 2}; !slices.Equal(have, want) {
		t.Errorf("Addition takes the bank's nonces %v, want %v", have, want)
	}
	if have, want := nonces(pending[testUserAddress]), []uint64{0}; !slices.Equal(have, want) {
		t.Errorf("Addition takes the user's nonces %v, want %v", have, want)
	}
}

// TestAppendPayloadRecreation checks that a payload adds to the block of a
// re-creation it takes, goes on adding to its best block after one it doesn't
// take, and stops adding after an addition whose seal failed.
func TestAppendPayloadRecreation(t *testing.T) {
	t.Run("taken", func(t *testing.T) {
		at := newAppendTest(t, nil)
		payload := newPayload(nil, nil, nil, engine.PayloadID{})
		low := at.tx(0, 0, 2)
		at.add(low)
		open := at.rebuild(payload, nil)

		high := at.tx(1, 0, 5)
		at.add(high)
		open = at.rebuild(payload, open)
		at.holds(payload, high, low)

		next := at.tx(0, 1, 2)
		at.add(next)
		at.append(payload, open)
		at.holds(payload, high, low, next)
	})
	t.Run("refused", func(t *testing.T) {
		at := newAppendTest(t, nil)
		payload := newPayload(nil, nil, nil, engine.PayloadID{})
		kept := at.tx(0, 0, 5)
		at.add(kept)
		open := at.rebuild(payload, nil)

		// The pool dropped the block's transaction: the re-creation builds an
		// empty block, which pays less.
		at.pool.Clear()
		open = at.rebuild(payload, open)
		at.holds(payload, kept)

		late := at.tx(1, 0, 2)
		at.add(late)
		at.append(payload, open)
		at.holds(payload, kept, late)
	})
	t.Run("dropped", func(t *testing.T) {
		at := newAppendTest(t, nil)
		payload := newPayload(nil, nil, nil, engine.PayloadID{})
		first := at.tx(0, 0, 2)
		at.add(first)
		open := at.rebuild(payload, nil)

		// Without the withdrawal queue's code, the seal's system call fails.
		open.state.SetCode(params.WithdrawalQueueAddress, nil, tracing.CodeChangeUnspecified)
		at.add(at.tx(0, 1, 2))
		if open = at.append(payload, open); open != nil {
			t.Fatal("Payload goes on adding after a failed seal")
		}
		at.holds(payload, first)
	})
}

// TestAppendPayloadMissed checks that an addition calls for a re-creation, once,
// for a replacement of a transaction the block holds, and for one that doesn't
// fit but pays more than one the block holds; and for nothing else.
func TestAppendPayloadMissed(t *testing.T) {
	// check adds what arrived twice: only the first may call for a re-creation.
	check := func(at *appendTest, payload *Payload, open *environment, want bool) *environment {
		at.t.Helper()
		if open = at.append(payload, open); at.recreate != want {
			at.t.Fatalf("Addition calls for a re-creation: %v, want %v", at.recreate, want)
		}
		if open = at.append(payload, open); at.recreate {
			at.t.Fatal("The next addition calls for a re-creation")
		}
		return open
	}
	t.Run("replacement", func(t *testing.T) {
		at := newAppendTest(t, nil)
		payload := newPayload(nil, nil, nil, engine.PayloadID{})
		first, second := at.tx(0, 0, 2), at.tx(0, 1, 2)
		at.add(first)
		open := at.rebuild(payload, nil)
		at.add(second)
		open = check(at, payload, open, false)
		at.holds(payload, first, second)

		replacement := at.tx(0, 0, 4)
		at.add(replacement)
		open = check(at, payload, open, true)
		at.holds(payload, first, second)

		open = at.rebuild(payload, open)
		at.holds(payload, replacement, second)
		check(at, payload, open, false)
	})
	// full returns a payload whose block leaves this much gas, and holds
	// transactions of the bank with tips of 5 and 3 gwei.
	full := func(t *testing.T, left uint64) (*appendTest, *Payload, *environment, []*types.Transaction) {
		at := newAppendTest(t, nil)
		payload := newPayload(nil, nil, nil, engine.PayloadID{})
		held := []*types.Transaction{at.burn(0, 0, 5, 16_000_000), at.burn(0, 1, 3, 14_000_000-left)}
		at.add(held...)
		open := at.rebuild(payload, nil)
		at.holds(payload, held...)
		return at, payload, open, held
	}
	t.Run("outbid", func(t *testing.T) {
		at, payload, open, held := full(t, 400_000)
		high := at.tx(1, 0, 4) // uses less gas than its limit
		at.add(high)
		open = check(at, payload, open, true)
		at.holds(payload, held...)

		open = at.rebuild(payload, open)
		at.holds(payload, held[0], high, held[1])
		check(at, payload, open, false)
	})
	t.Run("refused", func(t *testing.T) {
		at, payload, open, held := full(t, 10_000) // too little for any transaction
		at.add(at.burn(1, 0, 4, 1_000_000))
		open = check(at, payload, open, true)

		// The re-creation has no room for the block's cheapest after it, and
		// pays less: the payload keeps its block, and no other re-creation
		// follows.
		open = at.rebuild(payload, open)
		at.holds(payload, held...)
		check(at, payload, open, false)
	})
	t.Run("cheap", func(t *testing.T) {
		at, payload, open, held := full(t, 400_000)
		at.add(at.tx(1, 0, 3)) // as much as the block's cheapest
		check(at, payload, open, false)
		at.holds(payload, held...)
	})
	t.Run("fits", func(t *testing.T) {
		at, payload, open, held := full(t, 400_000)
		small := at.burn(1, 0, 4, 390_000) // more gas than it leaves
		at.add(small)
		check(at, payload, open, false)
		at.holds(payload, append(held, small)...)
	})
	t.Run("size", func(t *testing.T) {
		at := newAppendTest(t, nil)
		payload := newPayload(nil, nil, nil, engine.PayloadID{})
		at.add(at.tx(0, 0, 2))
		open := at.rebuild(payload, nil)
		open.size = params.MaxBlockSize - maxBlockSizeBufferZone
		at.add(at.tx(1, 0, 3))
		check(at, payload, open, true)
	})
	t.Run("blobs", func(t *testing.T) {
		// The test has no blob pool: a block of a plain transaction with a tip
		// of 2 gwei and one with a tip of 5 and all the blobs but one.
		at := newAppendTest(t, nil)
		at.add(at.tx(0, 0, 2))
		open := at.rebuild(newPayload(nil, nil, nil, engine.PayloadID{}), nil)
		open.txs = append(open.txs, types.NewTx(&types.BlobTx{GasTipCap: uint256.NewInt(5 * params.GWei), GasFeeCap: uint256.NewInt(100 * params.GWei)}))
		open.blobs = at.miner.maxBlobsPerBlock(open.header.Time) - 1

		var candidates []*txpool.LazyTransaction
		for i, c := range []struct{ tip, feeCap, blobs, gas uint64 }{
			{6, 100, 2, 21000}, // left out
			{5, 100, 2, 21000},
			{6, 5, 2, 21000}, // the base fee, 875M, leaves less of the tip
			{6, 100, 1, 21000},
			{3, 100, 1, 40_000_000}, // left out for its gas, for which the plain one could leave
			{3, 100, 2, 40_000_000},
		} {
			candidates = append(candidates, &txpool.LazyTransaction{
				Hash: common.Hash{byte(i)}, GasTipCap: uint256.NewInt(c.tip * params.GWei), GasFeeCap: uint256.NewInt(c.feeCap * params.GWei),
				Gas: c.gas, BlobGas: c.blobs * params.BlobTxBlobGasPerBlob,
			})
		}
		if have, want := at.miner.leftOut(open, candidates, 1, 0), []common.Hash{{0}, {4}}; !slices.Equal(have, want) {
			t.Fatalf("Left out %x, want %x", have, want)
		}
	})
}

// TestAppendPayloadPBT checks that on a partitioned binary tree before Cancun,
// a block whose second addition destroys a contract the first one created has
// the state of the block built afresh: the tree keeps code after its account
// is deleted, so the state must not be hashed between additions.
func TestAppendPayloadPBT(t *testing.T) {
	at := newAppendTest(t, func(config *params.ChainConfig) {
		config.CancunTime, config.PragueTime, config.OsakaTime = nil, nil, nil
		config.PBTTime = new(uint64)
	})
	at.args.BeaconRoot, at.args.SlotNum = nil, nil
	payload := newPayload(nil, nil, nil, engine.PayloadID{})
	first := at.transfer(1, 0, common.Address{0xaa})
	at.add(first)
	open := at.rebuild(payload, nil)

	// The contract's code is PUSH0, SELFDESTRUCT.
	create := at.call(0, 0, nil, common.FromHex("0x615fff5f526002601ef3"))
	at.add(create)
	open = at.append(payload, open)

	contract := crypto.CreateAddress(testBankAddress, 0)
	destroy := at.call(0, 1, &contract, nil)
	at.add(destroy)
	at.append(payload, open)
	block, receipts, _ := at.holds(payload, first, create, destroy)
	at.checkFresh(block, receipts)
	if _, err := at.chain.InsertChain(types.Blocks{block}); err != nil {
		t.Fatalf("Failed to import the block: %v", err)
	}
}

// TestAppendPayloadLoop checks when buildPayload re-creates a payload's block:
// for a transaction that can't be added, at the next addition, and at the
// recommit interval after a build or an addition that failed or was
// interrupted. Otherwise it only adds to the block. The clock is simulated.
func TestAppendPayloadLoop(t *testing.T) {
	const (
		interval = 200 * time.Millisecond
		recommit = 2 * time.Second
	)
	run := func(name string, test func(*loopTest)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(newLoopTest(t, interval, recommit)) })
		})
	}
	run("additions", func(lt *loopTest) {
		low, high := lt.tx(0, 0, 2), lt.tx(1, 0, 5)
		lt.add(low)
		lt.start(false)
		lt.wants(0, low)
		lt.add(high)
		lt.wants(interval, low, high) // a re-creation would put high first
		lt.wants(5*recommit, low, high)

		replacement := lt.tx(0, 0, 4)
		lt.add(replacement)
		lt.wants(interval, high, replacement)
		lt.built(0, 5*recommit+2*interval)
	})
	run("failed build", func(lt *loopTest) {
		lt.add(lt.failing(0, 2))
		lt.start(false)
		tx := lt.tx(0, 0, 4)
		time.Sleep(recommit + interval)
		lt.add(tx)
		lt.wants(recommit, tx)
		lt.built(0, recommit, 2*recommit)
	})
	run("failed addition", func(lt *loopTest) {
		first := lt.tx(0, 0, 2)
		lt.add(first)
		lt.start(false)
		lt.add(lt.failing(1, 2))
		lt.wants(recommit+interval, first)
		tx := lt.tx(1, 0, 4)
		lt.add(tx)
		lt.wants(recommit, tx, first)
		lt.built(0, recommit, 2*recommit)
	})
	run("failed re-creation", func(lt *loopTest) {
		first, second := lt.tx(0, 0, 2), lt.tx(1, 0, 3)
		lt.add(first)
		lt.start(false)
		lt.add(lt.failing(0, 4)) // replaces the first
		lt.wants(interval, first)
		lt.add(second) // still taken at the end
		lt.wants(interval, first, second)
		lt.built(0, interval)
		lt.wants(recommit, first, second)
		lt.built(0, interval, interval+recommit)
	})
	run("interrupted addition", func(lt *loopTest) {
		first, second := lt.tx(0, 0, 2), lt.tx(1, 0, 3)
		lt.add(first)
		lt.subpool.delays = []time.Duration{0, 0, interval, interval} // two for each fill
		lt.start(false)
		lt.add(second)
		lt.wants(3*interval, first)
		lt.wants(interval, first, second)
		lt.wants(3*recommit, first, second) // the re-creation pays the same
		lt.built(0, recommit)
	})
	run("interrupted re-creation", func(lt *loopTest) {
		first, replacement := lt.tx(0, 0, 2), lt.tx(0, 0, 4)
		lt.add(first)
		lt.subpool.delays = []time.Duration{0, 0, 0, 0, recommit, recommit}
		lt.start(false)
		lt.add(replacement)
		lt.wants(interval+2*recommit, replacement)
		lt.wants(recommit, replacement)
		lt.built(0, interval, interval+2*recommit)
	})
	run("blob transaction", func(lt *loopTest) {
		tx := lt.tx(0, 0, 2)
		lt.add(tx)
		lt.subpool.blobs = map[common.Address][]*txpool.LazyTransaction{{1}: {{ // never fits
			Gas: 40_000_000, BlobGas: params.BlobTxBlobGasPerBlob, GasTipCap: uint256.NewInt(5 * params.GWei), GasFeeCap: uint256.NewInt(100 * params.GWei),
		}}}
		lt.start(false)
		lt.wants(recommit, tx)
		lt.built(0, interval)
	})
	run("interrupted build", func(lt *loopTest) {
		tx := lt.tx(0, 0, 2)
		lt.add(tx)
		lt.subpool.delays = []time.Duration{recommit, recommit}
		lt.start(false)
		lt.wants(3*recommit, tx)
		lt.built(0, 2*recommit)
	})
	run("witness", func(lt *loopTest) {
		tx := lt.tx(0, 0, 2)
		lt.add(tx)
		lt.start(true)
		lt.wants(recommit, tx)
		lt.built(0, recommit)
		if lt.payload.fullWitness == nil {
			t.Fatal("Payload built with a witness has none")
		}
	})
}

// loopTest is a payload that buildPayload builds in a bubble of synctest.
type loopTest struct {
	*appendTest
	payload *Payload
	began   time.Time
	subpool *loopPool

	mu     sync.Mutex
	builds []time.Duration // when each block was started, the empty one too
}

// newLoopTest returns a loopTest on a chain where a call of the withdrawal queue
// makes the block's seal fail: the queue stores 1 for any caller but the system
// address, and then fails for that one.
func newLoopTest(t *testing.T, interval, recommit time.Duration) *loopTest {
	lt := new(loopTest)
	lt.appendTest = newAppendTest(t, nil, types.GenesisAlloc{params.WithdrawalQueueAddress: {
		Code: common.FromHex("0x3373fffffffffffffffffffffffffffffffffffffffe14601f5760015f55005b5f54602657005bfe"),
	}})
	lt.miner.config.AppendInterval, lt.miner.config.Recommit = interval, recommit
	lt.miner.engine = &loopEngine{lt.miner.engine, lt}

	lt.subpool = &loopPool{LegacyPool: legacypool.New(testTxPoolConfig, lt.chain)}
	pool, err := txpool.New(testTxPoolConfig.PriceLimit, lt.chain, []txpool.SubPool{lt.subpool})
	if err != nil {
		t.Fatalf("txpool.New failed: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	lt.pool, lt.miner.txpool = pool, pool
	return lt
}

// failing signs a transaction of key's account that calls the withdrawal queue.
func (lt *loopTest) failing(key, tip uint64) *types.Transaction {
	return types.MustSignNewTx(lt.key(key), lt.signer, &types.DynamicFeeTx{
		ChainID:   lt.signer.ChainID(),
		To:        &params.WithdrawalQueueAddress,
		GasTipCap: new(big.Int).SetUint64(tip * params.GWei),
		GasFeeCap: new(big.Int).SetUint64((tip + 10) * params.GWei),
		Gas:       1_000_000,
	})
}

// start requests the payload, and returns once its first block is built.
func (lt *loopTest) start(witness bool) {
	lt.t.Helper()
	lt.began = time.Now()
	payload, err := lt.miner.buildPayload(context.Background(), lt.args, witness)
	if err != nil {
		lt.t.Fatalf("Failed to build payload: %v", err)
	}
	lt.t.Cleanup(func() { payload.Resolve() })
	lt.payload = payload
	synctest.Wait()
}

// wants checks the payload's block after a while.
func (lt *loopTest) wants(after time.Duration, want ...*types.Transaction) {
	lt.t.Helper()
	time.Sleep(after)
	synctest.Wait()
	lt.holds(lt.payload, want...)
}

// built checks when the payload's block was built from the start.
func (lt *loopTest) built(want ...time.Duration) {
	lt.t.Helper()
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if have := lt.builds[1:]; !slices.Equal(have, want) { // the first is the empty block
		lt.t.Fatalf("Block built at %v, want %v", have, want)
	}
}

// loopEngine records when the payload's blocks are started.
type loopEngine struct {
	consensus.Engine
	lt *loopTest
}

func (e *loopEngine) Prepare(chain consensus.ChainHeaderReader, header *types.Header) error {
	e.lt.mu.Lock()
	e.lt.builds = append(e.lt.builds, time.Since(e.lt.began))
	e.lt.mu.Unlock()
	return e.Engine.Prepare(chain, header)
}

// loopPool is a pool that may take a while to return the pending transactions,
// and may have some with blobs.
type loopPool struct {
	*legacypool.LegacyPool
	delays []time.Duration // of its next answers
	blobs  map[common.Address][]*txpool.LazyTransaction
}

func (p *loopPool) Pending(filter txpool.PendingFilter) (map[common.Address][]*txpool.LazyTransaction, int) {
	if len(p.delays) > 0 {
		time.Sleep(p.delays[0])
		p.delays = p.delays[1:]
	}
	if filter.BlobTxs {
		return maps.Clone(p.blobs), len(p.blobs)
	}
	return p.LegacyPool.Pending(filter)
}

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
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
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
}

// drainAddress holds code that sends the balance of the account running it to
// the zero address: an account delegated to it (EIP-7702) is emptied by a call.
var drainAddress = common.Address{0xd4}

// newAppendTest returns a test miner on a chain with every fork to Osaka, as
// configure changes it.
func newAppendTest(t *testing.T, configure func(*params.ChainConfig)) *appendTest {
	config := *params.MergedTestChainConfig
	if configure != nil {
		configure(&config)
	}
	alloc := core.SystemContractAllocs()
	alloc[testBankAddress] = types.Account{Balance: testBankFunds}
	alloc[testUserAddress] = types.Account{Balance: testBankFunds}
	alloc[drainAddress] = types.Account{Code: common.FromHex("0x5f5f5f5f475f5af100")} // CALL(GAS, 0, SELFBALANCE, 0, 0, 0, 0)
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

// recreate builds the payload's block afresh from the pool, as buildPayload
// does every recommit interval, and returns the environment to add to.
func (at *appendTest) recreate(payload *Payload, open *environment) *environment {
	return at.miner.runOpenBuildIteration(context.Background(), time.Now(), 0, payload, at.params(), open)
}

// append adds the pool's new transactions to open, as buildPayload does every
// append interval, and returns the environment to add to next.
func (at *appendTest) append(payload *Payload, open *environment) *environment {
	return at.miner.runAppendIteration(context.Background(), time.Now(), time.Minute, payload, at.params(), open)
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

// wait waits until the payload's full block holds n transactions, and returns
// the block.
func (at *appendTest) wait(payload *Payload, n int) *types.Block {
	at.t.Helper()
	var timedOut bool
	timeout := time.AfterFunc(10*time.Second, func() {
		payload.lock.Lock()
		defer payload.lock.Unlock()
		timedOut = true
		payload.cond.Broadcast()
	})
	defer timeout.Stop()

	payload.lock.Lock()
	defer payload.lock.Unlock()
	for payload.full == nil || len(payload.full.Transactions()) < n {
		if timedOut {
			held := 0
			if payload.full != nil {
				held = len(payload.full.Transactions())
			}
			at.t.Fatalf("Payload holds %d transactions after 10s, want %d", held, n)
		}
		payload.cond.Wait()
	}
	return payload.full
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
	open := at.recreate(payload, nil)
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
		at.add(at.tx(1, 1, 7))
		open = at.append(payload, open)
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
	open := at.recreate(payload, nil)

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
// without resolving the transactions, as the pool gives blob transactions.
func TestDropIncluded(t *testing.T) {
	at := newAppendTest(t, nil)
	payload := newPayload(nil, nil, nil, engine.PayloadID{})
	at.add(at.tx(0, 0, 2))
	open := at.recreate(payload, nil)
	open.revertedTxs = append(open.revertedTxs, at.tx(0, 5, 2), at.tx(0, 3, 2), at.tx(0, 4, 2), at.tx(0, 0, 3))

	lazy := func(nonce uint64) *txpool.LazyTransaction {
		return &txpool.LazyTransaction{Hash: common.Hash{byte(nonce)}, Nonce: nonce}
	}
	pending := map[common.Address][]*txpool.LazyTransaction{
		testBankAddress: {lazy(0), lazy(1), lazy(2), lazy(3), lazy(4)},
		testUserAddress: {lazy(0)},
	}
	open.dropIncluded(pending)

	nonces := func(list []*txpool.LazyTransaction) (have []uint64) {
		for _, ltx := range list {
			have = append(have, ltx.Nonce)
		}
		return have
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
		open := at.recreate(payload, nil)

		high := at.tx(1, 0, 5)
		at.add(high)
		open = at.recreate(payload, open)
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
		open := at.recreate(payload, nil)

		// The pool dropped the block's transaction: the re-creation builds an
		// empty block, which pays less.
		at.pool.Clear()
		open = at.recreate(payload, open)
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
		open := at.recreate(payload, nil)

		// Without the withdrawal queue's code, the seal's system call fails.
		open.state.SetCode(params.WithdrawalQueueAddress, nil, tracing.CodeChangeUnspecified)
		at.add(at.tx(0, 1, 2))
		if open = at.append(payload, open); open != nil {
			t.Fatal("Payload goes on adding after a failed seal")
		}
		at.holds(payload, first)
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
	open := at.recreate(payload, nil)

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

// TestAppendPayloadLoop checks that buildPayload adds a transaction that
// arrives once the payload's block is built, without re-creating the block,
// and that a payload built with a witness, which takes no additions, keeps its
// witness.
func TestAppendPayloadLoop(t *testing.T) {
	at := newAppendTest(t, nil)
	at.add(at.tx(0, 0, 2))
	payload, err := at.miner.buildPayload(context.Background(), at.args, false)
	if err != nil {
		t.Fatalf("Failed to build payload: %v", err)
	}
	defer payload.Resolve()
	at.wait(payload, 1)
	at.add(at.tx(0, 1, 2))
	at.wait(payload, 2)

	witnessed, err := at.miner.buildPayload(context.Background(), at.args, true)
	if err != nil {
		t.Fatalf("Failed to build payload with witness: %v", err)
	}
	defer witnessed.Resolve()
	at.wait(witnessed, 2)
	witnessed.lock.Lock()
	defer witnessed.lock.Unlock()
	if witnessed.fullWitness == nil {
		t.Fatal("Payload built with a witness has none")
	}
}

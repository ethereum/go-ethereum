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

package framepool

import (
	"crypto/ecdsa"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

// testBlockChain returns independent head states just like the real chain. The
// synthetic roots identify snapshots; no simulation state is ever stored back.
type testBlockChain struct {
	config *params.ChainConfig
	lock   sync.Mutex
	head   *types.Header
	states map[common.Hash]*state.StateDB
	blocks map[common.Hash]*types.Block
	hook   func(common.Hash)
}

func (c *testBlockChain) Config() *params.ChainConfig { return c.config }
func (c *testBlockChain) CurrentBlock() *types.Header {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.head
}
func (c *testBlockChain) GetBlock(hash common.Hash, _ uint64) *types.Block {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.blocks[hash]
}
func (c *testBlockChain) StateAt(root common.Hash, number *big.Int, time uint64) (*state.StateDB, error) {
	c.lock.Lock()
	var statedb *state.StateDB
	if template := c.states[root]; template != nil {
		statedb = template.Copy()
	}
	hook := c.hook
	c.lock.Unlock()
	if hook != nil {
		hook(root)
	}
	if statedb == nil {
		return nil, fmt.Errorf("missing state %v", root)
	}
	return statedb, nil
}
func (c *testBlockChain) setHook(hook func(common.Hash)) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.hook = hook
}

// pauseStateAt replaces the hook by one that blocks the first opening of the
// state at root: entered is closed once that caller waits, and it resumes when
// release is closed. Later openings pass, so a competing caller can overtake.
func (c *testBlockChain) pauseStateAt(root common.Hash) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	c.setHook(func(opened common.Hash) {
		if opened == root && paused.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	})
	return entered, release
}

// strictReserver fails the test when the pool releases a sender it does not
// hold, such as one released twice.
type strictReserver struct {
	txpool.Reserver
	t *testing.T
}

func (r *strictReserver) Release(addr common.Address) error {
	err := r.Reserver.Release(addr)
	if err != nil {
		r.t.Errorf("release of %v: %v", addr, err)
	}
	return err
}

func poolKey(t testing.TB, id int) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.HexToECDSA(fmt.Sprintf("%064x", id))
	if err != nil {
		t.Fatal(err)
	}
	return key
}
func poolAddress(t testing.TB, id int) common.Address {
	t.Helper()
	return crypto.PubkeyToAddress(poolKey(t, id).PublicKey)
}

func setupFramePool(t *testing.T, slots uint64, change func(*state.StateDB)) (*FramePool, *testBlockChain, txpool.Reserver) {
	t.Helper()
	return setupFramePoolConfig(t, slots, change, nil)
}

// setupFramePoolConfig is setupFramePool with the chain config adjusted by
// configure before the pool starts.
func setupFramePoolConfig(t *testing.T, slots uint64, change func(*state.StateDB), configure func(*params.ChainConfig)) (*FramePool, *testBlockChain, txpool.Reserver) {
	t.Helper()
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	if configure != nil {
		configure(&config)
	}
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	for id := range 32 {
		statedb.SetBalance(poolAddress(t, id+1), uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
	}
	statedb.SetCode(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, tracing.CodeChangeUnspecified)
	if change != nil {
		change(statedb)
	}
	head := &types.Header{Root: common.BigToHash(big.NewInt(1)), Number: big.NewInt(1), Time: 100, GasLimit: 30_000_000, GasUsed: 15_000_000, BaseFee: big.NewInt(10), Difficulty: new(big.Int)}
	chain := &testBlockChain{
		config: &config, head: head, states: map[common.Hash]*state.StateDB{head.Root: statedb},
		blocks: map[common.Hash]*types.Block{head.Hash(): types.NewBlockWithHeader(head)},
	}
	tracker := txpool.NewReservationTracker()
	pool := New(Config{GlobalSlots: slots, PriceBump: 10}, chain, nil)
	if err := pool.Init(1, head, &strictReserver{Reserver: tracker.NewHandle(0), t: t}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool, chain, tracker.NewHandle(1)
}

func signedPoolTx(t *testing.T, senderID, payerID int, nonce, fee, tip uint64, deadline *uint64, alter func(*types.FrameTx)) *types.Transaction {
	t.Helper()
	sender := poolAddress(t, senderID)
	frames := []types.Frame{verifyFrame(types.ApproveExecutionAndPayment)}
	keys := []*ecdsa.PrivateKey{poolKey(t, senderID)}
	if payerID != 0 {
		payer := poolAddress(t, payerID)
		frames = []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 30_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Flags: types.ApprovePayment, Target: &payer, GasLimits: types.Limits{Execution: 30_000, State: params.AccountCreationSize * params.CostPerStateByte}, Value: new(uint256.Int)},
		}
		keys = append(keys, poolKey(t, payerID))
	}
	if deadline != nil {
		target := params.FrameTxExpiryVerifier
		data := make([]byte, params.FrameTxExpiryDataLen)
		binary.BigEndian.PutUint64(data, *deadline)
		frames = append([]types.Frame{{Mode: types.ModeVerify, Target: &target, Data: data, GasLimits: types.Limits{Execution: 10_000}, Value: new(uint256.Int)}}, frames...)
	}
	// The proof frames lead the list; the signature hash commits to each
	// proof's length, so they are signed over placeholders of the final
	// length. alter sees the proof frames at the front.
	proofs := make([]types.Frame, len(keys))
	for i, key := range keys {
		proofs[i] = secp256k1ProofFrame(crypto.PubkeyToAddress(key.PublicKey))
	}
	inner := &types.FrameTx{
		ChainID: uint256.MustFromBig(params.AllDevChainProtocolChanges.ChainID), Sender: sender, Nonce: nonce, Frames: append(proofs, frames...),
		Fees: types.Fees{MaxPriorityFeePerGas: uint256.NewInt(tip)},
	}
	if alter != nil {
		alter(inner)
	}
	// Unless altered, the max_fee budget is fee per unit of max_gas.
	if inner.Fees.MaxFee == nil {
		maxGas, err := types.FrameTxMaxGas(inner.Frames, inner.Sender)
		if err != nil {
			t.Fatal(err)
		}
		inner.Fees.MaxFee = new(uint256.Int).Mul(uint256.NewInt(fee), uint256.NewInt(maxGas))
	}
	hash := types.LatestSigner(params.AllDevChainProtocolChanges).Hash(types.NewTx(inner))
	for i, key := range keys {
		signProofFrame(t, &inner.Frames[i], hash, key)
	}
	return types.NewTx(inner)
}

// forgeProof returns tx with the proof of its first proof frame zeroed, so
// that its claim no longer holds.
func forgeProof(tx *types.Transaction) *types.Transaction {
	inner := &types.FrameTx{
		ChainID: uint256.MustFromBig(tx.ChainId()), Nonce: tx.Nonce(), Sender: *tx.FrameSender(),
		Frames: slices.Clone(tx.Frames()),
		Fees:   types.Fees{MaxFee: tx.FrameMaxFee(), MaxPriorityFeePerGas: uint256.MustFromBig(tx.GasTipCap())},
	}
	data := slices.Clone(inner.Frames[0].Data)
	clear(data[params.FrameTxClaimLength:])
	inner.Frames[0].Data = data
	return types.NewTx(inner)
}

func addPoolTx(t *testing.T, pool *FramePool, tx *types.Transaction, want error) {
	t.Helper()
	if err := pool.Add([]*types.Transaction{tx}, true)[0]; !errors.Is(err, want) {
		t.Fatalf("Add %s: got %v, want %v", tx.Hash(), err, want)
	}
}

// subscribeEvents listens with both subscription modes until test cleanup.
func subscribeEvents(t *testing.T, pool *FramePool, capacity int) (discover, insert chan core.NewTxsEvent) {
	t.Helper()
	discover, insert = make(chan core.NewTxsEvent, capacity), make(chan core.NewTxsEvent, capacity)
	subDiscover := pool.SubscribeTransactions(discover, false)
	subInsert := pool.SubscribeTransactions(insert, true)
	t.Cleanup(func() {
		subInsert.Unsubscribe()
		subDiscover.Unsubscribe()
	})
	return discover, insert
}

// assertNoEvent fails with reason if a buffered subscription holds an event.
func assertNoEvent(t *testing.T, events chan core.NewTxsEvent, reason string) {
	t.Helper()
	select {
	case got := <-events:
		t.Fatalf("%s: %v", reason, got.Txs)
	default:
	}
}
func assertLive(t *testing.T, pool *FramePool, tx *types.Transaction, want bool) {
	t.Helper()
	if got := pool.Has(tx.Hash()); got != want {
		t.Fatalf("transaction %s live=%v, want %v", tx.Hash(), got, want)
	}
}
func assertReleased(t *testing.T, other txpool.Reserver, sender common.Address) {
	t.Helper()
	if err := other.Hold(sender); err != nil {
		t.Fatalf("sender reservation leaked: %v", err)
	}
	if err := other.Release(sender); err != nil {
		t.Fatal(err)
	}
}

// Accounting and the eviction heap must refer to exactly the accepted contents,
// including after rejection, replacement, capacity eviction and head changes.
func assertFramePoolConsistent(t *testing.T, p *FramePool) {
	t.Helper()
	p.lock.RLock()
	defer p.lock.RUnlock()
	usages := make(map[common.Address]*payerUsage)
	var used uint64
	for sender, entry := range p.txs {
		hash := entry.tx.Hash()
		if sender != entry.sender || p.all[hash] != entry || p.evict[entry.index] != entry {
			t.Fatal("live transaction missing from lookup or eviction heap")
		}
		used += numSlots(entry.tx)
		usage := usages[entry.payer]
		if usage == nil {
			usage = &payerUsage{txs: make(map[common.Hash]*frameTx)}
			usages[entry.payer] = usage
		}
		if _, overflow := usage.reserved.AddOverflow(&usage.reserved, &entry.maxCost); overflow {
			t.Fatal("payer reservation overflow")
		}
		usage.txs[hash] = entry
		if entry.codedPaymaster {
			usage.coded++
		}
		if usage.coded > MaxPendingTxsUsingNonCanonicalPaymaster || usage.reserved.Gt(entry.payerBalance) {
			t.Fatal("payer overcommitted")
		}
	}
	if used != p.slots || len(p.all) != len(p.txs) || len(p.evict) != len(p.txs) || !reflect.DeepEqual(usages, p.payers) {
		t.Fatal("pool accounting inconsistent with live contents")
	}
	for i := 1; i < len(p.evict); i++ {
		if compareEviction(p.evict[i], p.evict[(i-1)/2]) < 0 {
			t.Fatal("eviction heap is out of order")
		}
	}
}

func TestValidateTxBasics(t *testing.T) {
	pool, _, _ := setupFramePool(t, 10, nil)
	valid := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
	for _, tc := range []struct {
		name  string
		alter func(*types.FrameTx)
		want  error
	}{
		{"shape before proof", func(tx *types.FrameTx) { tx.Frames = append(tx.Frames, verifyFrame(types.ApproveExecutionAndPayment)) }, ErrInvalidPrefix},
		{"execution budget before proof", func(tx *types.FrameTx) { tx.Frames[1].GasLimits.Execution = MaxVerifyGas }, ErrPrefixGasLimit},
		{"state budget before proof", func(tx *types.FrameTx) { tx.Frames[1].GasLimits.State = MaxVerifyStateGas + 1 }, ErrPrefixGasLimit},
		{"tip below the pool's before proof", func(tx *types.FrameTx) { tx.Fees.MaxPriorityFeePerGas = new(uint256.Int) }, txpool.ErrTxGasPriceTooLow},
		{"bad proof", nil, core.ErrFrameTxInvalidExecution},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := forgeProof(signedPoolTx(t, 1, 0, 0, 20, 2, nil, tc.alter))
			if err := pool.ValidateTxBasics(tx); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			addPoolTx(t, pool, tx, tc.want) // Admission rejects it the same way.
		})
	}
	if err := pool.ValidateTxBasics(valid); err != nil {
		t.Fatal(err)
	}
	underfunded := signedPoolTx(t, 1, 0, 0, 20, 2, nil, func(tx *types.FrameTx) {
		tx.Frames[0].GasLimits.Execution--
	})
	if err := pool.ValidateTxBasics(underfunded); !errors.Is(err, core.ErrFrameTxInvalidExecution) {
		t.Fatalf("valid proof one gas short: %v", err)
	}
	pool.hasPendingAuth = func(addr common.Address) bool { return addr == poolAddress(t, 1) }
	if err := pool.ValidateTxBasics(valid); err != nil {
		t.Fatalf("stateless validation consulted pending authorizations: %v", err)
	}
	addPoolTx(t, pool, valid, txpool.ErrInflightTxLimitReached)
}

func TestForgedAdmissionAndReplacement(t *testing.T) {
	pool, _, other := setupFramePool(t, 10, nil)
	victim := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, victim, nil)
	// Neither a bad proof nor a valid one for the wrong signer can
	// displace a pending sender or acquire a fresh sender's hold.
	for _, sender := range []int{1, 3} {
		attack := signedPoolTx(t, 2, 0, 0, 40, 4, nil, func(tx *types.FrameTx) {
			tx.Sender = poolAddress(t, sender)
		})
		for _, tx := range []*types.Transaction{forgeProof(attack), attack} {
			addPoolTx(t, pool, tx, core.ErrFrameTxInvalidExecution)
			assertLive(t, pool, victim, true)
			assertReleased(t, other, poolAddress(t, 3))
			assertFramePoolConsistent(t, pool)
		}
	}
}

func TestPayerReplacementAccounting(t *testing.T) {
	initial := signedPoolTx(t, 1, 20, 0, 20, 2, nil, nil)
	same := signedPoolTx(t, 1, 20, 0, 22, 3, nil, nil)
	moved := signedPoolTx(t, 1, 21, 0, 25, 4, nil, nil)
	pool, _, _ := setupFramePool(t, 10, func(s *state.StateDB) {
		s.SetBalance(poolAddress(t, 20), same.FrameMaxFee(), tracing.BalanceChangeUnspecified)
		s.SetBalance(poolAddress(t, 21), moved.FrameMaxFee(), tracing.BalanceChangeUnspecified)
		s.SetBalance(poolAddress(t, 22), new(uint256.Int), tracing.BalanceChangeUnspecified)
	})
	addPoolTx(t, pool, initial, nil)
	addPoolTx(t, pool, same, nil) // Fits only after crediting the replaced cost.
	// A payer that cannot cover the cost at head is rejected before execution.
	addPoolTx(t, pool, signedPoolTx(t, 1, 22, 0, 25, 4, nil, nil), core.ErrInsufficientFunds)
	assertLive(t, pool, same, true)
	assertFramePoolConsistent(t, pool)
	addPoolTx(t, pool, moved, nil)
	// Reuse the old payer's released exposure from a different sender.
	addPoolTx(t, pool, signedPoolTx(t, 2, 20, 0, 20, 2, nil, nil), nil)
	assertFramePoolConsistent(t, pool)
}

func TestCapacityEvictionOrder(t *testing.T) {
	pool, _, other := setupFramePool(t, 2, nil)
	near, far := uint64(101), uint64(102)
	first := signedPoolTx(t, 1, 0, 0, 100, 30, &near, nil)
	second := signedPoolTx(t, 2, 0, 0, 100, 1, &far, nil)
	addPoolTx(t, pool, first, nil)
	addPoolTx(t, pool, second, nil)
	third := signedPoolTx(t, 3, 0, 0, 100, 2, nil, nil)
	addPoolTx(t, pool, third, nil)
	assertLive(t, pool, first, false)
	assertLive(t, pool, second, true)
	assertReleased(t, other, poolAddress(t, 1))
	fourth := signedPoolTx(t, 4, 0, 0, 100, 3, nil, nil)
	addPoolTx(t, pool, fourth, nil)
	assertLive(t, pool, second, false)
	fifth := signedPoolTx(t, 5, 0, 0, 100, 4, nil, nil)
	addPoolTx(t, pool, fifth, nil)
	assertLive(t, pool, third, false)
	addPoolTx(t, pool, signedPoolTx(t, 6, 0, 0, 100, 3, nil, nil), txpool.ErrUnderpriced)
	assertLive(t, pool, fourth, true)
	assertLive(t, pool, fifth, true)
	assertReleased(t, other, poolAddress(t, 6))
	// A finite deadline, even MaxUint64, cannot displace an unexpiring tx.
	deadline := uint64(math.MaxUint64)
	addPoolTx(t, pool, signedPoolTx(t, 6, 0, 0, 1000, 1000, &deadline, nil), txpool.ErrUnderpriced)
	assertFramePoolConsistent(t, pool)
}

func TestCapacityEffectiveTipAndFailedHold(t *testing.T) {
	pool, _, other := setupFramePool(t, 2, nil)
	lowEffective := signedPoolTx(t, 1, 0, 0, 11, 10, nil, nil) // Effective tip 1, not 10.
	otherTx := signedPoolTx(t, 2, 0, 0, 100, 2, nil, nil)
	addPoolTx(t, pool, lowEffective, nil)
	addPoolTx(t, pool, otherTx, nil)
	discover, insert := subscribeEvents(t, pool, 1)
	if err := other.Hold(poolAddress(t, 3)); err != nil {
		t.Fatal(err)
	}
	newTx := signedPoolTx(t, 3, 0, 0, 100, 3, nil, nil)
	addPoolTx(t, pool, newTx, txpool.ErrAlreadyReserved)
	assertLive(t, pool, lowEffective, true)
	assertLive(t, pool, otherTx, true)
	assertFramePoolConsistent(t, pool)
	for _, events := range []chan core.NewTxsEvent{discover, insert} {
		assertNoEvent(t, events, "failed sender hold emitted an acceptance event")
	}
	if err := other.Release(poolAddress(t, 3)); err != nil {
		t.Fatal(err)
	}
	addPoolTx(t, pool, newTx, nil)
	assertLive(t, pool, lowEffective, false)
	assertLive(t, pool, otherTx, true)
	assertFramePoolConsistent(t, pool)
}

func TestCapacityAllVictimsAndReplacementCredit(t *testing.T) {
	pool, _, _ := setupFramePool(t, 2, nil)
	low := signedPoolTx(t, 1, 0, 0, 100, 1, nil, nil)
	high := signedPoolTx(t, 2, 0, 0, 100, 10, nil, nil)
	addPoolTx(t, pool, low, nil)
	addPoolTx(t, pool, high, nil)
	large := func(tx *types.FrameTx) {
		tx.Frames = append(tx.Frames, types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: make([]byte, txSlotSize)})
	}
	// The newcomer needs two victims but outranks only the cheapest one.
	addPoolTx(t, pool, signedPoolTx(t, 3, 0, 0, 100, 5, nil, large), txpool.ErrUnderpriced)
	assertLive(t, pool, low, true)
	assertLive(t, pool, high, true)
	// Replacing the cheapest entry excludes its slot and priority from victims.
	replacement := signedPoolTx(t, 1, 0, 0, 110, 11, nil, large)
	addPoolTx(t, pool, replacement, nil)
	assertLive(t, pool, low, false)
	assertLive(t, pool, high, false)
	assertLive(t, pool, replacement, true)
	assertFramePoolConsistent(t, pool)
}

func TestResetRefreshesEffectiveTips(t *testing.T) {
	pool, chain, _ := setupFramePool(t, 2, nil)
	capped := signedPoolTx(t, 1, 0, 0, 20, 10, nil, nil)
	uncapped := signedPoolTx(t, 2, 0, 0, 100, 5, nil, nil)
	addPoolTx(t, pool, capped, nil)
	addPoolTx(t, pool, uncapped, nil)
	assertSimulations(t, pool, 2)
	old := chain.CurrentBlock()
	next := chain.extend(old, 101, nil)
	next.BaseFee = big.NewInt(19)
	pool.Reset(old, next)
	assertSimulations(t, pool, 2)
	addPoolTx(t, pool, signedPoolTx(t, 3, 0, 0, 100, 6, nil, nil), nil)
	assertLive(t, pool, capped, false)
	assertLive(t, pool, uncapped, true)
	assertFramePoolConsistent(t, pool)
}

// A transaction needing several slots displaces the lowest priorities, wherever
// they sit in the heap, and only if it outranks every one of them.
func TestCapacityMultipleVictims(t *testing.T) {
	pool, _, _ := setupFramePool(t, 4, nil)
	var txs []*types.Transaction
	for i, tip := range []uint64{4, 2, 5, 3} {
		txs = append(txs, signedPoolTx(t, i+1, 0, 0, 100, tip, nil, nil))
		addPoolTx(t, pool, txs[i], nil)
	}
	threeSlots := func(tx *types.FrameTx) {
		tx.Frames = append(tx.Frames, types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: make([]byte, 2*txSlotSize)})
	}
	addPoolTx(t, pool, signedPoolTx(t, 5, 0, 0, 100, 4, nil, threeSlots), txpool.ErrUnderpriced)
	for _, tx := range txs {
		assertLive(t, pool, tx, true)
	}
	winner := signedPoolTx(t, 5, 0, 0, 100, 5, nil, threeSlots)
	addPoolTx(t, pool, winner, nil)
	assertLive(t, pool, winner, true)
	for i, tx := range txs {
		assertLive(t, pool, tx, i == 2)
	}
	assertFramePoolConsistent(t, pool)
}

func TestPendingFiltersAndLiveRetrieval(t *testing.T) {
	pool, _, _ := setupFramePool(t, 10, nil)
	tx := signedPoolTx(t, 1, 0, 0, 20, 5, nil, nil)
	addPoolTx(t, pool, tx, nil)
	for _, tc := range []struct {
		name   string
		filter txpool.PendingFilter
		want   int
	}{
		{"plain", txpool.PendingFilter{}, 1},
		{"blob only", txpool.PendingFilter{BlobTxs: true}, 0},
		{"tip cap", txpool.PendingFilter{MinTip: uint256.NewInt(6)}, 0},
		{"base fee alone", txpool.PendingFilter{BaseFee: uint256.NewInt(21)}, 0},
		{"effective tip", txpool.PendingFilter{BaseFee: uint256.NewInt(18), MinTip: uint256.NewInt(3)}, 0},
		{"effective tip equality", txpool.PendingFilter{BaseFee: uint256.NewInt(18), MinTip: uint256.NewInt(2)}, 1},
		{"gas cap", txpool.PendingFilter{GasLimitCap: tx.Gas() - 1}, 0},
		{"gas cap equality", txpool.PendingFilter{GasLimitCap: tx.Gas()}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending, count := pool.Pending(tc.filter)
			if count != tc.want || len(pending) != tc.want {
				t.Fatalf("got %d pending, want %d", count, tc.want)
			}
			if count == 1 && pending[poolAddress(t, 1)][0].Resolve() != tx {
				t.Fatal("lazy transaction did not resolve the accepted transaction")
			}
		})
	}
	var decoded types.Transaction
	if err := rlp.DecodeBytes(pool.GetRLP(tx.Hash(), 72), &decoded); err != nil || decoded.Hash() != tx.Hash() {
		t.Fatalf("network transaction retrieval failed: %v", err)
	}
	if pool.GetMetadata(tx.Hash()).Size != tx.Size() || pool.Status(tx.Hash()) != txpool.TxStatusPending {
		t.Fatal("live metadata or status incorrect")
	}
	pending, queued := pool.Content()
	from, queue := pool.ContentFrom(poolAddress(t, 1))
	if len(queued) != 0 || len(queue) != 0 || len(pending[poolAddress(t, 1)]) != 1 || len(from) != 1 || from[0] != tx {
		t.Fatal("pending content incorrect")
	}
	pool.Clear()
	if from, _ = pool.ContentFrom(poolAddress(t, 1)); len(from) != 0 {
		t.Fatal("removed transaction remains in the sender's content")
	}
	if pool.Get(tx.Hash()) != nil || pool.GetRLP(tx.Hash(), 72) != nil || pool.GetMetadata(tx.Hash()) != nil || pool.Status(tx.Hash()) != txpool.TxStatusUnknown {
		t.Fatal("removed transaction remains exposed to retrieval or announcements")
	}
}

func TestAcceptedEventsAndRemoval(t *testing.T) {
	pool, _, other := setupFramePool(t, 1, nil)
	discover, insert := subscribeEvents(t, pool, 10)
	first := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
	low := signedPoolTx(t, 2, 0, 0, 20, 1, nil, nil)
	lowBump := signedPoolTx(t, 1, 0, 0, 22, 2, nil, nil)
	forged := forgeProof(signedPoolTx(t, 1, 0, 0, 40, 4, nil, nil))
	replacement := signedPoolTx(t, 1, 0, 0, 22, 3, nil, nil)
	errs := pool.Add([]*types.Transaction{first, low, lowBump, forged, replacement}, true)
	for i, want := range []error{nil, txpool.ErrUnderpriced, txpool.ErrReplaceUnderpriced, core.ErrFrameTxInvalidExecution, nil} {
		if !errors.Is(errs[i], want) {
			t.Fatalf("Add %d: got %v, want %v", i, errs[i], want)
		}
	}
	pool.SetGasTip(big.NewInt(4))
	assertLive(t, pool, replacement, false)
	assertReleased(t, other, poolAddress(t, 1))
	for _, events := range []chan core.NewTxsEvent{discover, insert} {
		for _, want := range []*types.Transaction{first, replacement} {
			select {
			case got := <-events:
				if len(got.Txs) != 1 || got.Txs[0] != want {
					t.Fatalf("unexpected acceptance event: %v", got)
				}
			default:
				t.Fatal("missing acceptance event")
			}
		}
		assertNoEvent(t, events, "rejected or removed transaction emitted acceptance event")
	}
	// Raising the floor released exposure as well as the sender reservation.
	pool.SetGasTip(big.NewInt(1))
	addPoolTx(t, pool, first, nil)
	pool.Clear()
	assertReleased(t, other, poolAddress(t, 1))
	assertFramePoolConsistent(t, pool)
}

// While an event is blocked, a subscriber can read the pool and submit a
// transaction that fails the nonce check without publishing a second event.
func TestAcceptedEventsSubscriberReadsPool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _, _ := setupFramePool(t, 10, nil)
		tx := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
		discover, insert := subscribeEvents(t, pool, 0)
		done := make(chan error, 1)
		go func() { done <- pool.Add([]*types.Transaction{tx}, true)[0] }()
		synctest.Wait()
		assertLive(t, pool, tx, true)
		addPoolTx(t, pool, signedPoolTx(t, 2, 0, 1, 20, 2, nil, nil), core.ErrNonceTooHigh)
		for _, events := range []chan core.NewTxsEvent{discover, insert} {
			if got := <-events; !slices.Equal(got.Txs, []*types.Transaction{tx}) {
				t.Fatalf("acceptance events: got %v, want %v", got.Txs, tx)
			}
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		assertFramePoolConsistent(t, pool)
	})
}

// An undrained subscription can delay publication, but it must neither
// block pool reads nor prevent shutdown from releasing the publisher.
func TestAcceptedEventsStalledSubscriber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, _, _ := setupFramePool(t, 2, nil)
		sub := pool.SubscribeTransactions(make(chan core.NewTxsEvent), true)
		defer sub.Unsubscribe()
		tx := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
		done := make(chan error, 1)
		go func() { done <- pool.Add([]*types.Transaction{tx}, true)[0] }()
		synctest.Wait()
		assertLive(t, pool, tx, true)
		select {
		case <-done:
			t.Fatal("admission did not wait for publication")
		default:
		}
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

// Close drops the contents with their sender reservations, after which the
// pool refuses transactions, one still being simulated included, and ignores
// new heads.
func TestCloseReleasesPool(t *testing.T) {
	pool, chain, other := setupFramePool(t, 10, nil)
	tx := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, tx, nil)
	entered, release := chain.pauseStateAt(chain.CurrentBlock().Root)
	simulating, result := signedPoolTx(t, 2, 0, 0, 20, 2, nil, nil), make(chan error, 1)
	go func() { result <- pool.Add([]*types.Transaction{simulating}, true)[0] }()
	<-entered
	for range 2 { // Closing twice is harmless.
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	if err := <-result; !errors.Is(err, ErrClosed) {
		t.Fatalf("admission across Close: %v", err)
	}
	assertReleased(t, other, poolAddress(t, 2))
	addPoolTx(t, pool, tx, ErrClosed)
	old := chain.CurrentBlock()
	pool.Reset(old, chain.extend(old, 101, nil))
	if pool.head.Load() != old {
		t.Fatal("closed pool followed the new head")
	}
	assertLive(t, pool, tx, false)
	assertReleased(t, other, poolAddress(t, 1))
	assertFramePoolConsistent(t, pool)
}

func TestCheckedPayerCostAndExposure(t *testing.T) {
	max := new(uint256.Int).SetAllOne()
	// Each budget is roughly two thirds of the maximum balance.
	budget := new(uint256.Int).Div(max, uint256.NewInt(3))
	budget.Lsh(budget, 1)
	pool, _, other := setupFramePool(t, 10, func(s *state.StateDB) {
		s.SetBalance(poolAddress(t, 20), max, tracing.BalanceChangeUnspecified)
	})
	tx := func(sender int, fee *uint256.Int) *types.Transaction {
		return signedPoolTx(t, sender, 20, 0, 20, 2, nil, func(tx *types.FrameTx) { tx.Fees.MaxFee = fee })
	}
	first := tx(1, budget)
	addPoolTx(t, pool, first, nil)
	// Individually solvent, but the sum overflows uint256.
	addPoolTx(t, pool, tx(2, budget), core.ErrInsufficientFunds)
	addPoolTx(t, pool, tx(3, max), core.ErrInsufficientFunds)
	assertLive(t, pool, first, true)
	assertReleased(t, other, poolAddress(t, 2))
	assertReleased(t, other, poolAddress(t, 3))
	assertFramePoolConsistent(t, pool)
}

func TestConcurrentPayerAdmission(t *testing.T) {
	var txs []*types.Transaction
	var largest uint256.Int
	for id := range 10 {
		tx := signedPoolTx(t, id+1, 20, 0, 20, 2, nil, nil)
		txs = append(txs, tx)
		if cost := tx.FrameMaxFee(); cost.Gt(&largest) {
			largest.Set(cost)
		}
	}
	pool, _, other := setupFramePool(t, 32, func(s *state.StateDB) {
		s.SetBalance(poolAddress(t, 20), new(uint256.Int).Mul(&largest, uint256.NewInt(5)), tracing.BalanceChangeUnspecified)
	})
	var wg sync.WaitGroup
	errs := make([]error, len(txs))
	for i, tx := range txs {
		wg.Go(func() { errs[i] = pool.Add([]*types.Transaction{tx}, true)[0] })
	}
	wg.Wait()
	var accepted int
	for i, err := range errs {
		if err == nil {
			accepted++
		} else {
			if !errors.Is(err, core.ErrInsufficientFunds) {
				t.Fatalf("unexpected admission error: %v", err)
			}
			assertReleased(t, other, *txs[i].FrameSender())
		}
	}
	if accepted != 5 {
		t.Fatalf("admitted %d transactions, want payer's capacity of 5", accepted)
	}
	assertFramePoolConsistent(t, pool)
}

func TestAdmissionCheapPoolRejections(t *testing.T) {
	pool, chain, other := setupFramePool(t, 1, nil)
	initial := signedPoolTx(t, 1, 0, 0, 101, 10, nil, nil)
	addPoolTx(t, pool, initial, nil)
	chain.setHook(func(common.Hash) { t.Fatal("cheap rejection opened a simulation state") })
	events, _ := subscribeEvents(t, pool, 1)
	addPoolTx(t, pool, initial, txpool.ErrAlreadyKnown)
	deadline := uint64(101)
	for _, test := range []struct {
		sender          int
		nonce, fee, tip uint64
		deadline        *uint64
		want            error
	}{
		{1, 1, 112, 11, nil, ErrSenderPending},
		{1, 0, 112, 10, nil, txpool.ErrReplaceUnderpriced},
		{1, 0, 101, 11, nil, txpool.ErrReplaceUnderpriced},
		{1, 0, 111, 11, nil, txpool.ErrReplaceUnderpriced}, // Less than a 10% increase.
		{2, 0, 101, 9, nil, txpool.ErrUnderpriced},
		{2, 0, 101, 10, nil, txpool.ErrUnderpriced},
		{2, 0, 101, 20, &deadline, txpool.ErrUnderpriced},
	} {
		tx := signedPoolTx(t, test.sender, 0, test.nonce, test.fee, test.tip, test.deadline, nil)
		forged := forgeProof(tx)
		if err := pool.ValidateTxBasics(forged); !errors.Is(err, core.ErrFrameTxInvalidExecution) {
			t.Fatalf("stateless validation skipped proof: %v", err)
		}
		addPoolTx(t, pool, forged, test.want)
		addPoolTx(t, pool, tx, test.want)
		assertNoEvent(t, events, "cheap rejection emitted acceptance")
		assertLive(t, pool, initial, true)
		assertReleased(t, other, poolAddress(t, 2))
		assertFramePoolConsistent(t, pool)
	}
	chain.setHook(nil)
	replacement := signedPoolTx(t, 1, 0, 0, 112, 11, nil, nil)
	addPoolTx(t, pool, replacement, nil)
	assertLive(t, pool, initial, false)
	assertLive(t, pool, replacement, true)
	if err := other.Hold(poolAddress(t, 1)); !errors.Is(err, txpool.ErrAlreadyReserved) {
		t.Fatalf("replacement lost sender hold: %v", err)
	}
	if pending, queued := pool.Stats(); pending != 1 || queued != 0 || pool.Nonce(poolAddress(t, 1)) != 1 {
		t.Fatalf("one-sender stats: pending=%d queued=%d", pending, queued)
	}
	assertFramePoolConsistent(t, pool)
}

// A protocol claim that does not hold depends on no state, so its rejection
// carries txpool.ErrProofVerificationError, on which the fetcher drops the
// delivering peer. Only a verifier that ran and rejected its claim sets it:
// every budget is checked before any verifier runs. No simulation runs for
// it, and the pool goes on to the next transaction of the batch.
func TestClaimCheckViolation(t *testing.T) {
	claimKey := common.HashLength - common.AddressLength // a claim's key holds the signer's address
	for _, tc := range []struct {
		name      string
		tx        *types.Transaction
		reason    string
		violation bool
	}{
		{"invalid signature", forgeProof(signedPoolTx(t, 2, 0, 0, 20, 2, nil, nil)), "proof frame 0: claim does not hold", true},
		{"second claim", signedPoolTx(t, 2, 20, 0, 20, 2, nil, func(tx *types.FrameTx) {
			copy(tx.Frames[1].Data[claimKey:], poolAddress(t, 3).Bytes())
		}), "proof frame 1: claim does not hold", true},
		{"later budget before a failing claim", forgeProof(signedPoolTx(t, 2, 20, 0, 20, 2, nil, func(tx *types.FrameTx) {
			tx.Frames[1].GasLimits.Execution = secp256k1ProofGas - 1
		})), "proof frame 1 cannot cover its verifier", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, _, _ := setupFramePool(t, 10, nil)
			pool.simulations.Store(0)
			errs := pool.Add([]*types.Transaction{tc.tx, signedPoolTx(t, 3, 0, 0, 20, 2, nil, nil)}, true)
			err := errs[0]
			if errs[1] != nil {
				t.Fatalf("next transaction refused: %v", errs[1])
			}
			if !errors.Is(err, core.ErrFrameTxInvalidExecution) || !strings.Contains(err.Error(), tc.reason) || errors.Is(err, txpool.ErrProofVerificationError) != tc.violation {
				t.Fatalf("got %v, want %q with violation %v", err, tc.reason, tc.violation)
			}
			if errors.Is(err, txpool.ErrValidationExecuted) {
				t.Fatalf("claim rejection carries the execution marker: %v", err)
			}
			assertSimulations(t, pool, 1)
			assertFramePoolConsistent(t, pool)
		})
	}
}

// Near a fork, honest peers on either side may check a claim under other
// rules, so a claim that does not hold is refused without the violation.
func TestFailedClaimNearFork(t *testing.T) {
	activation := uint64(50) // the head is at 100
	pool, _, _ := setupFramePoolConfig(t, 10, nil, func(config *params.ChainConfig) {
		config.BogotaTime = &activation
	})
	err := pool.Add([]*types.Transaction{forgeProof(signedPoolTx(t, 2, 0, 0, 20, 2, nil, nil))}, true)[0]
	if !errors.Is(err, core.ErrFrameTxInvalidExecution) || errors.Is(err, txpool.ErrProofVerificationError) {
		t.Fatalf("got %v, want a claim rejection without the violation", err)
	}
}

// nearFork holds from claimForkMargin before an activation until just short of
// claimForkMargin after it.
func TestNearFork(t *testing.T) {
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
	activation := uint64(1000)
	config.BogotaTime = &activation
	for _, tc := range []struct {
		time uint64
		near bool
	}{
		{0, false},
		{activation - claimForkMargin - 1, false},
		{activation - claimForkMargin, true},
		{activation + claimForkMargin - 1, true},
		{activation + claimForkMargin, false},
	} {
		if near := nearFork(&config, tc.time); near != tc.near {
			t.Errorf("time %d: got near %v, want %v", tc.time, near, tc.near)
		}
	}
}

// Pool policy rechecked at commit can reject a candidate after its prefix ran.
// An intervening admission can invalidate an early pool check. Only failures
// after execution carry the marker, and duplicates are never charged.
func TestAdmissionExecutionMarker(t *testing.T) {
	plain := signedPoolTx(t, 1, 0, 0, 22, 3, nil, nil)
	sponsored := signedPoolTx(t, 1, 20, 0, 22, 3, nil, nil)
	winner := signedPoolTx(t, 2, 20, 0, 40, 4, nil, nil)
	for _, tc := range []struct {
		name                   string
		candidate, intervening *types.Transaction
		setup                  func(*state.StateDB)
		want                   error
		marked                 bool
	}{
		{"known", plain, plain, nil, txpool.ErrAlreadyKnown, false},
		{"replacement", plain, signedPoolTx(t, 1, 0, 0, 40, 4, nil, nil), nil, txpool.ErrReplaceUnderpriced, true},
		{"capacity", plain, signedPoolTx(t, 2, 0, 0, 40, 4, nil, nil), nil, txpool.ErrUnderpriced, true},
		{"gas tip", plain, nil, nil, txpool.ErrTxGasPriceTooLow, true},
		{"pending authorization", plain, nil, nil, txpool.ErrInflightTxLimitReached, true},
		{"nonce", signedPoolTx(t, 1, 0, 1, 20, 2, nil, nil), nil, nil, core.ErrNonceTooHigh, false},
		{"default sponsor", sponsored, winner, nil, nil, false},
		{"coded paymaster", sponsored, winner, func(s *state.StateDB) {
			s.SetCode(poolAddress(t, 20), approveCode(program.New(), types.ApprovePayment), tracing.CodeChangeUnspecified)
		}, txpool.ErrInflightTxLimitReached, false},
		{"payer exposure", sponsored, winner, func(s *state.StateDB) {
			s.SetBalance(poolAddress(t, 20), winner.FrameMaxFee(), tracing.BalanceChangeUnspecified)
		}, core.ErrInsufficientFunds, false},
		{"trace violation", plain, nil, func(s *state.StateDB) {
			s.SetCode(poolAddress(t, 1), approveCode(program.New().Op(vm.NUMBER, vm.POP), types.ApproveExecutionAndPayment), tracing.CodeChangeUnspecified)
		}, ErrTraceViolation, true},
		{"failed verify", plain, nil, func(s *state.StateDB) {
			s.SetCode(poolAddress(t, 1), []byte{byte(vm.PUSH0), byte(vm.DUP1), byte(vm.REVERT)}, tracing.CodeChangeUnspecified)
		}, core.ErrFrameTxInvalidExecution, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slots := uint64(10)
			if tc.want == txpool.ErrUnderpriced {
				slots = 1
			}
			pool, chain, other := setupFramePool(t, slots, tc.setup)
			if tc.want == txpool.ErrReplaceUnderpriced {
				addPoolTx(t, pool, signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil), nil)
			}
			// The auth check is after the early checks but before simLock.
			// Commit another transaction exactly in this window.
			if tc.intervening != nil {
				pool.hasPendingAuth = func(common.Address) bool {
					pool.hasPendingAuth = nil
					addPoolTx(t, pool, tc.intervening, nil)
					pool.simulations.Store(0)
					return false
				}
			} else if tc.want == txpool.ErrTxGasPriceTooLow {
				chain.setHook(func(common.Hash) { pool.SetGasTip(big.NewInt(4)) })
			} else if tc.want == txpool.ErrInflightTxLimitReached {
				// The legacy pool accepts one for the sender while the prefix runs.
				chain.setHook(func(common.Hash) { pool.hasPendingAuth = func(common.Address) bool { return true } })
			}
			err := pool.Add([]*types.Transaction{tc.candidate}, true)[0]
			if !errors.Is(err, tc.want) || errors.Is(err, txpool.ErrValidationExecuted) != tc.marked {
				t.Fatalf("got %v, want %v with execution marker %v", err, tc.want, tc.marked)
			}
			if tc.marked || tc.want == nil {
				assertSimulations(t, pool, 1)
			} else {
				assertSimulations(t, pool, 0)
			}
			if tc.intervening != nil {
				assertLive(t, pool, tc.intervening, true)
			}
			assertLive(t, pool, tc.candidate, tc.want == nil || tc.want == txpool.ErrAlreadyKnown)
			if tc.want != nil && tc.want != txpool.ErrAlreadyKnown && tc.want != txpool.ErrReplaceUnderpriced {
				assertReleased(t, other, poolAddress(t, 1))
			}
			if tc.intervening != nil && tc.want == txpool.ErrInflightTxLimitReached {
				// Replacement gets credit for its own coded paymaster slot.
				addPoolTx(t, pool, signedPoolTx(t, 2, 20, 0, 44, 5, nil, nil), nil)
			}
			assertFramePoolConsistent(t, pool)
		})
	}
}

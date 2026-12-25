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
	"slices"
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
	config := *params.AllDevChainProtocolChanges
	config.AmsterdamTime = new(uint64)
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

func expiryFrame(deadline uint64) types.Frame {
	return types.Frame{
		Mode: types.ModeVerify, Target: &params.FrameTxExpiryVerifier, GasLimits: types.Limits{Execution: 10_000},
		Data: binary.BigEndian.AppendUint64(nil, deadline), Value: new(uint256.Int),
	}
}

func signedPoolTx(t *testing.T, senderID int, nonce, fee, tip uint64, deadline *uint64, alter func(*types.FrameTx)) *types.Transaction {
	t.Helper()
	sender := poolAddress(t, senderID)
	frames := []types.Frame{secp256k1ProofFrame(sender)}
	if deadline != nil {
		frames = append(frames, expiryFrame(*deadline))
	}
	frames = append(frames, verifyFrame(types.ApproveExecutionAndPayment))
	inner := &types.FrameTx{
		ChainID: uint256.MustFromBig(params.AllDevChainProtocolChanges.ChainID), Sender: sender, Nonce: nonce, Frames: frames,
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
	signProofFrame(t, &inner.Frames[0], hash, poolKey(t, senderID))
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
	clear(data[len(data)-65:])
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
	var used uint64
	for sender, entry := range p.txs {
		hash := entry.tx.Hash()
		if sender != entry.sender || p.all[hash] != entry || p.byPayload[entry.tx.PayloadHash()] != entry || p.evict[entry.index] != entry {
			t.Fatal("live transaction missing from lookup or eviction heap")
		}
		used += numSlots(entry.tx)
	}
	if used != p.slots || len(p.all) != len(p.txs) || len(p.byPayload) != len(p.txs) || len(p.evict) != len(p.txs) {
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
	valid := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
	for _, tc := range []struct {
		name  string
		alter func(*types.FrameTx)
		want  error
	}{
		{"shape before proof", func(tx *types.FrameTx) { tx.Frames = append(tx.Frames, verifyFrame(types.ApproveExecutionAndPayment)) }, ErrInvalidPrefix},
		{"execution budget before proof", func(tx *types.FrameTx) { tx.Frames[1].GasLimits.Execution = MaxVerifyGas }, ErrPrefixGasLimit},
		{"state budget before proof", func(tx *types.FrameTx) { tx.Frames[1].GasLimits.State = MaxVerifyStateGas + 1 }, ErrPrefixGasLimit},
		{"tip below the pool's before proof", func(tx *types.FrameTx) { tx.Fees.MaxPriorityFeePerGas = new(uint256.Int) }, txpool.ErrTxGasPriceTooLow},
		{"wrong chain", func(tx *types.FrameTx) { tx.ChainID = uint256.NewInt(123456) }, txpool.ErrInvalidSender},
		{"malformed flags", func(tx *types.FrameTx) { tx.Frames[1].Flags = types.FlagsLimit }, types.ErrFrameTxInvalidFormat},
		{"bad proof", nil, core.ErrFrameTxInvalidExecution},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := forgeProof(signedPoolTx(t, 1, 0, 20, 2, nil, tc.alter))
			violation := tc.want == core.ErrFrameTxInvalidExecution || tc.want == txpool.ErrInvalidSender || tc.want == types.ErrFrameTxInvalidFormat
			for _, err := range []error{pool.ValidateTxBasics(tx), pool.Add([]*types.Transaction{tx}, true)[0]} {
				if !errors.Is(err, tc.want) || errors.Is(err, txpool.ErrInvalidFrameTx) != violation {
					t.Fatalf("got %v, want %v (peer violation: %v)", err, tc.want, violation)
				}
			}
		})
	}
	if err := pool.ValidateTxBasics(valid); err != nil {
		t.Fatal(err)
	}
	underfunded := signedPoolTx(t, 1, 0, 20, 2, nil, func(tx *types.FrameTx) {
		tx.Frames[0].GasLimits.Execution--
	})
	if err := pool.ValidateTxBasics(underfunded); !errors.Is(err, core.ErrFrameTxInvalidExecution) || !errors.Is(err, txpool.ErrInvalidFrameTx) {
		t.Fatalf("valid proof one gas short: %v", err)
	}
	pool.hasPendingAuth = func(addr common.Address) bool { return addr == poolAddress(t, 1) }
	if err := pool.ValidateTxBasics(valid); err != nil {
		t.Fatalf("stateless validation consulted pending authorizations: %v", err)
	}
	addPoolTx(t, pool, valid, txpool.ErrInflightTxLimitReached)
}

func TestProofRejectionAtFork(t *testing.T) {
	pool, chain, _ := setupFramePool(t, 10, nil)
	activation := chain.head.Time
	chain.config.BogotaTime = &activation
	tx := forgeProof(signedPoolTx(t, 1, 0, 20, 2, nil, nil))
	if err := pool.ValidateTxBasics(tx); !errors.Is(err, core.ErrFrameTxInvalidExecution) || errors.Is(err, txpool.ErrInvalidFrameTx) {
		t.Fatalf("invalid proof at activation should be rejected without disconnect: %v", err)
	}
}

func TestForgedAdmissionAndReplacement(t *testing.T) {
	pool, _, other := setupFramePool(t, 10, nil)
	victim := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, victim, nil)
	// Neither a bad proof nor a valid one for the wrong signer can
	// displace a pending sender or acquire a fresh sender's hold.
	for _, sender := range []int{1, 3} {
		attack := signedPoolTx(t, 2, 0, 40, 4, nil, func(tx *types.FrameTx) {
			tx.Sender = poolAddress(t, sender)
		})
		for _, tx := range []*types.Transaction{forgeProof(attack), attack} {
			err := pool.Add([]*types.Transaction{tx}, true)[0]
			if !errors.Is(err, core.ErrFrameTxInvalidExecution) || errors.Is(err, txpool.ErrInvalidFrameTx) != (tx != attack) || errors.Is(err, txpool.ErrValidationExecuted) != (tx == attack) {
				t.Fatalf("wrong classification for proof (valid claim: %v): %v", tx == attack, err)
			}
			assertLive(t, pool, victim, true)
			assertReleased(t, other, poolAddress(t, 3))
			assertFramePoolConsistent(t, pool)
		}
	}
}

func TestSenderReplacementBalance(t *testing.T) {
	initial := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
	replacement := signedPoolTx(t, 1, 0, 22, 3, nil, nil)
	pool, _, _ := setupFramePool(t, 10, func(s *state.StateDB) {
		s.SetBalance(poolAddress(t, 1), replacement.FrameMaxFee(), tracing.BalanceChangeUnspecified)
	})
	addPoolTx(t, pool, initial, nil)
	addPoolTx(t, pool, replacement, nil) // Covers exactly the new max_fee.
	assertLive(t, pool, initial, false)
	addPoolTx(t, pool, signedPoolTx(t, 1, 0, 25, 4, nil, nil), core.ErrInsufficientFunds)
	assertLive(t, pool, replacement, true)
	assertSimulations(t, pool, 2)
	assertFramePoolConsistent(t, pool)
}

func TestCapacityEvictionOrder(t *testing.T) {
	pool, _, other := setupFramePool(t, 2, nil)
	near, far := uint64(101), uint64(102)
	first := signedPoolTx(t, 1, 0, 100, 30, &near, nil)
	second := signedPoolTx(t, 2, 0, 100, 1, &far, nil)
	addPoolTx(t, pool, first, nil)
	addPoolTx(t, pool, second, nil)
	third := signedPoolTx(t, 3, 0, 100, 2, nil, nil)
	addPoolTx(t, pool, third, nil)
	assertLive(t, pool, first, false)
	assertLive(t, pool, second, true)
	assertReleased(t, other, poolAddress(t, 1))
	fourth := signedPoolTx(t, 4, 0, 100, 3, nil, nil)
	addPoolTx(t, pool, fourth, nil)
	assertLive(t, pool, second, false)
	fifth := signedPoolTx(t, 5, 0, 100, 4, nil, nil)
	addPoolTx(t, pool, fifth, nil)
	assertLive(t, pool, third, false)
	addPoolTx(t, pool, signedPoolTx(t, 6, 0, 100, 3, nil, nil), txpool.ErrUnderpriced)
	assertLive(t, pool, fourth, true)
	assertLive(t, pool, fifth, true)
	assertReleased(t, other, poolAddress(t, 6))
	// A finite deadline, even MaxUint64, cannot displace an unexpiring tx.
	deadline := uint64(math.MaxUint64)
	addPoolTx(t, pool, signedPoolTx(t, 6, 0, 1000, 1000, &deadline, nil), txpool.ErrUnderpriced)
	assertFramePoolConsistent(t, pool)
}

func TestCapacityEffectiveTipAndFailedHold(t *testing.T) {
	pool, chain, other := setupFramePool(t, 2, nil)
	lowEffective := signedPoolTx(t, 1, 0, 11, 10, nil, nil) // Effective tip 1, not 10.
	otherTx := signedPoolTx(t, 2, 0, 100, 2, nil, nil)
	addPoolTx(t, pool, lowEffective, nil)
	addPoolTx(t, pool, otherTx, nil)
	discover, insert := subscribeEvents(t, pool, 1)
	assertSimulations(t, pool, 2)
	sender := poolAddress(t, 3)
	if err := other.Hold(sender); err != nil {
		t.Fatal(err)
	}
	// A sender held by another pool is refused without running its prefix.
	newTx := signedPoolTx(t, 3, 0, 100, 3, nil, nil)
	if err := pool.Add([]*types.Transaction{newTx}, true)[0]; !errors.Is(err, txpool.ErrAlreadyReserved) || errors.Is(err, txpool.ErrValidationExecuted) {
		t.Fatalf("held sender: got %v, want unexecuted %v", err, txpool.ErrAlreadyReserved)
	}
	assertSimulations(t, pool, 0)
	// Another pool may still take the sender while the prefix runs. The commit
	// then fails without evicting anything.
	if err := other.Release(sender); err != nil {
		t.Fatal(err)
	}
	chain.setHook(func(common.Hash) {
		if err := other.Hold(sender); err != nil {
			t.Error(err)
		}
	})
	if err := pool.Add([]*types.Transaction{newTx}, true)[0]; !errors.Is(err, txpool.ErrAlreadyReserved) || !errors.Is(err, txpool.ErrValidationExecuted) {
		t.Fatalf("sender taken during simulation: got %v, want executed %v", err, txpool.ErrAlreadyReserved)
	}
	chain.setHook(nil)
	assertSimulations(t, pool, 1)
	assertLive(t, pool, lowEffective, true)
	assertLive(t, pool, otherTx, true)
	assertFramePoolConsistent(t, pool)
	for _, events := range []chan core.NewTxsEvent{discover, insert} {
		assertNoEvent(t, events, "failed sender hold emitted an acceptance event")
	}
	if err := other.Release(sender); err != nil {
		t.Fatal(err)
	}
	addPoolTx(t, pool, newTx, nil)
	assertLive(t, pool, lowEffective, false)
	assertLive(t, pool, otherTx, true)
	assertFramePoolConsistent(t, pool)
}

func TestCapacityAllVictimsAndReplacementCredit(t *testing.T) {
	pool, _, _ := setupFramePool(t, 2, nil)
	low := signedPoolTx(t, 1, 0, 100, 1, nil, nil)
	high := signedPoolTx(t, 2, 0, 100, 10, nil, nil)
	addPoolTx(t, pool, low, nil)
	addPoolTx(t, pool, high, nil)
	large := func(tx *types.FrameTx) {
		tx.Frames = append(tx.Frames, types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: make([]byte, txSlotSize)})
	}
	// The newcomer needs two victims but outranks only the cheapest one.
	addPoolTx(t, pool, signedPoolTx(t, 3, 0, 100, 5, nil, large), txpool.ErrUnderpriced)
	assertLive(t, pool, low, true)
	assertLive(t, pool, high, true)
	// Replacing the cheapest entry excludes its slot and priority from victims.
	replacement := signedPoolTx(t, 1, 0, 110, 11, nil, large)
	addPoolTx(t, pool, replacement, nil)
	assertLive(t, pool, low, false)
	assertLive(t, pool, high, false)
	assertLive(t, pool, replacement, true)
	assertFramePoolConsistent(t, pool)
}

func TestResetRefreshesEffectiveTips(t *testing.T) {
	pool, chain, _ := setupFramePool(t, 2, nil)
	capped := signedPoolTx(t, 1, 0, 20, 10, nil, nil)
	uncapped := signedPoolTx(t, 2, 0, 100, 5, nil, nil)
	addPoolTx(t, pool, capped, nil)
	addPoolTx(t, pool, uncapped, nil)
	assertSimulations(t, pool, 2)
	old := chain.CurrentBlock()
	next := chain.extend(old, 101, nil)
	next.BaseFee = big.NewInt(19)
	pool.Reset(old, next)
	assertSimulations(t, pool, 2)
	addPoolTx(t, pool, signedPoolTx(t, 3, 0, 100, 6, nil, nil), nil)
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
		txs = append(txs, signedPoolTx(t, i+1, 0, 100, tip, nil, nil))
		addPoolTx(t, pool, txs[i], nil)
	}
	threeSlots := func(tx *types.FrameTx) {
		tx.Frames = append(tx.Frames, types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: make([]byte, 2*txSlotSize)})
	}
	addPoolTx(t, pool, signedPoolTx(t, 5, 0, 100, 4, nil, threeSlots), txpool.ErrUnderpriced)
	for _, tx := range txs {
		assertLive(t, pool, tx, true)
	}
	winner := signedPoolTx(t, 5, 0, 100, 5, nil, threeSlots)
	addPoolTx(t, pool, winner, nil)
	assertLive(t, pool, winner, true)
	for i, tx := range txs {
		assertLive(t, pool, tx, i == 2)
	}
	assertFramePoolConsistent(t, pool)
}

func TestPendingFiltersAndLiveRetrieval(t *testing.T) {
	pool, _, _ := setupFramePool(t, 10, nil)
	tx := signedPoolTx(t, 1, 0, 20, 5, nil, nil)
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
	if err := rlp.DecodeBytes(pool.GetRLP(tx.PayloadHash(), 72), &decoded); err != nil || decoded.Hash() != tx.Hash() || decoded.PayloadHash() != tx.PayloadHash() {
		t.Fatalf("network transaction retrieval failed: %v", err)
	}
	if pool.GetRLP(tx.Hash(), 72) != nil || pool.GetMetadata(tx.Hash()) != nil || pool.HasPayload(tx.Hash()) {
		t.Fatal("network lookup matched canonical tx hash instead of payload hash")
	}
	if !pool.HasPayload(tx.PayloadHash()) || pool.GetPayload(tx.PayloadHash()) != tx || pool.GetMetadata(tx.PayloadHash()).Size != tx.Size() || pool.Status(tx.Hash()) != txpool.TxStatusPending {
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
	if pool.Get(tx.Hash()) != nil || pool.HasPayload(tx.PayloadHash()) || pool.GetRLP(tx.PayloadHash(), 72) != nil || pool.GetMetadata(tx.PayloadHash()) != nil || pool.Status(tx.Hash()) != txpool.TxStatusUnknown {
		t.Fatal("removed transaction remains exposed to retrieval or announcements")
	}
}

func TestAcceptedEventsAndRemoval(t *testing.T) {
	pool, _, other := setupFramePool(t, 1, nil)
	discover, insert := subscribeEvents(t, pool, 10)
	first := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
	low := signedPoolTx(t, 2, 0, 20, 1, nil, nil)
	lowBump := signedPoolTx(t, 1, 0, 22, 2, nil, nil)
	forged := forgeProof(signedPoolTx(t, 1, 0, 40, 4, nil, nil))
	replacement := signedPoolTx(t, 1, 0, 22, 3, nil, nil)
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
	// Raising the floor released the sender reservation.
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
		tx := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
		discover, insert := subscribeEvents(t, pool, 0)
		done := make(chan error, 1)
		go func() { done <- pool.Add([]*types.Transaction{tx}, true)[0] }()
		synctest.Wait()
		assertLive(t, pool, tx, true)
		addPoolTx(t, pool, signedPoolTx(t, 2, 1, 20, 2, nil, nil), core.ErrNonceTooHigh)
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
		tx := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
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
	tx := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, tx, nil)
	entered, release := chain.pauseStateAt(chain.CurrentBlock().Root)
	simulating, result := signedPoolTx(t, 2, 0, 20, 2, nil, nil), make(chan error, 1)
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

// Transactions valid in a block need not be eligible for public relay.
func TestRejectSponsoredAndDeployPrefixes(t *testing.T) {
	sender, sponsor := poolAddress(t, 1), poolAddress(t, 2)
	pay := verifyFrame(types.ApprovePayment)
	pay.Target = &sponsor
	exec := verifyFrame(types.ApproveExecution)
	self := verifyFrame(types.ApproveExecutionAndPayment)
	for _, tc := range []struct {
		name    string
		frames  []types.Frame
		code    []byte
		signers int
	}{
		{"default sponsor", []types.Frame{secp256k1ProofFrame(sender), secp256k1ProofFrame(sponsor), exec, pay}, nil, 2},
		{"coded paymaster", []types.Frame{secp256k1ProofFrame(sender), exec, pay}, approveCode(program.New(), types.ApprovePayment), 1},
		{"split self", []types.Frame{secp256k1ProofFrame(sender), exec, verifyFrame(types.ApprovePayment)}, nil, 1},
		{"deploy", []types.Frame{secp256k1ProofFrame(sender), {Mode: types.ModeDefault, Target: &sponsor, GasLimits: types.Limits{Execution: 10_000}}, self}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, chain, other := setupFramePool(t, 10, func(s *state.StateDB) {
				if tc.code != nil {
					s.SetCode(sponsor, tc.code, tracing.CodeChangeUnspecified)
				}
			})
			inner := &types.FrameTx{
				ChainID: uint256.MustFromBig(chain.config.ChainID), Sender: sender, Frames: tc.frames,
				Fees: types.Fees{MaxFee: uint256.NewInt(10_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
			}
			hash := pool.signer.Hash(types.NewTx(inner))
			for i := range tc.signers {
				signProofFrame(t, &inner.Frames[i], hash, poolKey(t, i+1))
			}
			tx := types.NewTx(inner)
			// The ordinary state transition still allows this prefix.
			head := chain.CurrentBlock()
			statedb, err := chain.StateAt(head.Root, head.Number, head.Time)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := core.TransactionToMessage(tx, pool.signer, head.BaseFee)
			if err != nil {
				t.Fatal(err)
			}
			author := common.Address{}
			evm := vm.NewEVM(core.NewEVMBlockContext(head, nil, &author), statedb, chain.config, vm.Config{})
			if _, err := core.ApplyMessage(evm, msg, nil); err != nil {
				t.Fatalf("block execution rejected transaction: %v", err)
			}
			chain.setHook(func(common.Hash) { t.Fatal("opened simulation state for disallowed prefix") })
			if err := pool.Add([]*types.Transaction{tx}, true)[0]; !errors.Is(err, ErrInvalidPrefix) || errors.Is(err, txpool.ErrInvalidFrameTx) {
				t.Fatalf("want local policy rejection, got %v", err)
			}
			assertLive(t, pool, tx, false)
			assertReleased(t, other, sender)
		})
	}
}

func TestConcurrentSenderAdmission(t *testing.T) {
	pool, _, _ := setupFramePool(t, 10, nil)
	var txs []*types.Transaction
	for i := uint64(1); i <= 10; i++ {
		txs = append(txs, signedPoolTx(t, 1, 0, 20*i, 2*i, nil, nil))
	}
	var wg sync.WaitGroup
	errs := make([]error, len(txs))
	for i, tx := range txs {
		wg.Go(func() { errs[i] = pool.Add([]*types.Transaction{tx}, true)[0] })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, txpool.ErrReplaceUnderpriced) {
			t.Fatalf("unexpected admission error: %v", err)
		}
	}
	// Even the final two prices differ by more than the 10% bump.
	assertLive(t, pool, txs[len(txs)-1], true)
	assertFramePoolConsistent(t, pool)
}

func TestAdmissionCheapPoolRejections(t *testing.T) {
	pool, chain, other := setupFramePool(t, 1, nil)
	initial := signedPoolTx(t, 1, 0, 101, 10, nil, nil)
	addPoolTx(t, pool, initial, nil)
	chain.setHook(func(common.Hash) { t.Fatal("cheap rejection opened a simulation state") })
	events, _ := subscribeEvents(t, pool, 1)
	addPoolTx(t, pool, initial, txpool.ErrAlreadyKnown)
	// Same-length variants are validated duplicates only after an incumbent
	// passed admission. Do not verify an alternate proof or punish its peer.
	variant := forgeProof(initial)
	if err := pool.ValidateTxBasics(variant); !errors.Is(err, txpool.ErrAlreadyKnown) {
		t.Fatalf("validated duplicate: %v", err)
	}
	addPoolTx(t, pool, variant, txpool.ErrAlreadyKnown)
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
		tx := signedPoolTx(t, test.sender, test.nonce, test.fee, test.tip, test.deadline, nil)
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
	replacement := signedPoolTx(t, 1, 0, 112, 11, nil, nil)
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

// Pool policy rechecked at commit can reject a candidate after its prefix ran.
// An intervening admission can invalidate an early pool check. Only failures
// after execution carry the marker, and duplicates are never charged.
func TestAdmissionExecutionMarker(t *testing.T) {
	plain := signedPoolTx(t, 1, 0, 22, 3, nil, nil)
	expired := uint64(99)
	for _, tc := range []struct {
		name                   string
		candidate, intervening *types.Transaction
		setup                  func(*state.StateDB)
		want                   error
		marked                 bool
	}{
		{"known", plain, plain, nil, txpool.ErrAlreadyKnown, false},
		{"replacement", plain, signedPoolTx(t, 1, 0, 40, 4, nil, nil), nil, txpool.ErrReplaceUnderpriced, true},
		{"capacity", plain, signedPoolTx(t, 2, 0, 40, 4, nil, nil), nil, txpool.ErrUnderpriced, true},
		{"gas tip", plain, nil, nil, txpool.ErrTxGasPriceTooLow, true},
		{"pending authorization", plain, nil, nil, txpool.ErrInflightTxLimitReached, true},
		{"nonce", signedPoolTx(t, 1, 1, 20, 2, nil, nil), nil, nil, core.ErrNonceTooHigh, false},
		{"past deadline", signedPoolTx(t, 1, 0, 20, 2, &expired, nil), nil, nil, core.ErrFrameTxInvalidExecution, false},
		{"sender balance", plain, nil, func(s *state.StateDB) {
			s.SetBalance(poolAddress(t, 1), new(uint256.Int).SubUint64(plain.FrameMaxFee(), 1), tracing.BalanceChangeUnspecified)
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
				addPoolTx(t, pool, signedPoolTx(t, 1, 0, 20, 2, nil, nil), nil)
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
			if !errors.Is(err, tc.want) || errors.Is(err, txpool.ErrValidationExecuted) != tc.marked || errors.Is(err, txpool.ErrInvalidFrameTx) {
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
			assertFramePoolConsistent(t, pool)
		})
	}
}

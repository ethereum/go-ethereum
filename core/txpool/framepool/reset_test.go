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
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
)

// extend creates either branch of a synthetic chain. Every snapshot has a unique
// root, including competing blocks at the same height. A nil access list models
// unavailable BAL data; an empty constructed list models an unrelated block.
func (c *testBlockChain) extend(parent *types.Header, timestamp uint64, txs []*types.Transaction, accesses *bal.ConstructionBlockAccessList, change func(*state.StateDB)) *types.Header {
	c.lock.Lock()
	defer c.lock.Unlock()
	next := types.CopyHeader(parent)
	next.ParentHash = parent.Hash()
	next.Number.Add(next.Number, common.Big1)
	next.Root = common.BigToHash(new(big.Int).SetUint64(uint64(len(c.states) + 1)))
	next.Time = timestamp
	statedb := c.states[parent.Root].Copy()
	if change != nil {
		change(statedb)
	}
	block := types.NewBlockWithHeader(next).WithBody(types.Body{Transactions: txs})
	if accesses != nil {
		list := accesses.ToEncodingObj()
		hash := list.Hash()
		next.BlockAccessListHash = &hash
		block = types.NewBlockWithHeader(next).WithBody(types.Body{Transactions: txs}).WithAccessList(list)
	}
	c.states[next.Root], c.blocks[next.Hash()], c.head = statedb, block, next
	return next
}

func assertSimulations(t *testing.T, p *FramePool, want uint64) {
	t.Helper()
	if got := p.simulations.Swap(0); got != want {
		t.Fatalf("prefix simulations: got %d, want %d", got, want)
	}
}

// Even a change outside the sender and payer can invalidate an approval.
// Use an empty block access list to ensure the head state is authoritative.
func TestResetValidation(t *testing.T) {
	sender, helper := poolAddress(t, 1), poolAddress(t, 20)
	slot := common.HexToHash("0x42")
	precompile := common.HexToAddress("0x0b")
	for _, test := range []struct {
		name    string
		program *program.Program
		change  func(*state.StateDB)
	}{
		{"sender storage", program.New().Push(slot).Op(vm.SLOAD, vm.ISZERO), func(s *state.StateDB) {
			s.SetState(sender, slot, common.HexToHash("0x01"))
		}},
		{"helper code", program.New().Call(nil, helper, 0, 0, 0, 0, 0), func(s *state.StateDB) {
			s.SetCode(helper, []byte{byte(vm.INVALID)}, tracing.CodeChangeUnspecified)
		}},
		{"precompile existence", program.New().Push(precompile).Op(vm.EXTCODEHASH, vm.ISZERO), func(s *state.StateDB) {
			s.SetBalance(precompile, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool, chain, other := setupFramePool(t, 10, func(s *state.StateDB) {
				code := approveCode(continueIf(test.program), types.ApproveExecutionAndPayment)
				s.SetCode(sender, types.AddressToEIP7702Delegation(simulationHelper), tracing.CodeChangeUnspecified)
				s.SetCode(simulationHelper, code, tracing.CodeChangeUnspecified)
				s.SetCode(helper, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
			})
			tx := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
			addPoolTx(t, pool, tx, nil)
			old := chain.CurrentBlock()
			pool.Reset(old, chain.extend(old, 101, nil, bal.NewConstructionBlockAccessList(), test.change))
			assertLive(t, pool, tx, false)
			assertReleased(t, other, sender)
			assertFramePoolConsistent(t, pool)
		})
	}
}

func TestResetPayerChanges(t *testing.T) {
	pool, chain, other := setupFramePool(t, 32, nil)
	sponsor := poolAddress(t, 20)
	var sponsored []*types.Transaction
	// Leave enough fee headroom for all 16 tips to be distinct.
	for id := 1; id <= 16; id++ {
		tx := signedPoolTx(t, id, 20, 0, 40, uint64(id), nil, nil)
		sponsored = append(sponsored, tx)
		addPoolTx(t, pool, tx, nil)
	}
	unrelated := signedPoolTx(t, 17, 0, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, unrelated, nil)
	assertSimulations(t, pool, 17)

	// First increase the balance by one wei, then leave just enough
	// for the ten highest priorities, finally install paymaster code.
	balance := new(uint256.Int)
	for _, tx := range sponsored[6:] {
		balance.Add(balance, tx.FrameMaxFee())
	}
	old := chain.CurrentBlock()
	code := approveCode(program.New(), types.ApprovePayment)
	for _, round := range []struct {
		balance *uint256.Int
		keep    int
	}{
		{uint256.NewInt(1e18 + 1), 16},
		{balance, 10},
		{nil, 1},
	} {
		next := chain.extend(old, old.Time+1, nil, nil, func(s *state.StateDB) {
			if round.balance != nil {
				s.SetBalance(sponsor, round.balance, tracing.BalanceChangeUnspecified)
			} else {
				s.SetCode(sponsor, code, tracing.CodeChangeUnspecified)
			}
		})
		pool.Reset(old, next)
		assertSimulations(t, pool, uint64(len(sponsored)+1))
		drop := len(sponsored) - round.keep
		for i, tx := range sponsored {
			assertLive(t, pool, tx, i >= drop)
			if i < drop {
				assertReleased(t, other, *tx.FrameSender())
			}
		}
		assertLive(t, pool, unrelated, true)
		assertFramePoolConsistent(t, pool)
		sponsored = sponsored[drop:]
		old = next
	}
}

// EIP-8151: ECRECOVER no longer answers once the owner disables its key.
func TestSelectiveResetOwnerCode(t *testing.T) {
	owner, ownerKey := poolAddress(t, 3), poolKey(t, 3)
	hash := crypto.Keccak256Hash([]byte("owner approves"))
	sig, err := crypto.Sign(hash[:], ownerKey)
	if err != nil {
		t.Fatal(err)
	}
	// ECRECOVER input: hash || v || r || s.
	input := make([]byte, 128)
	copy(input, hash[:])
	input[63] = sig[64] + 27
	copy(input[64:], sig[:64])
	pool, chain, other := setupFramePool(t, 10, func(s *state.StateDB) {
		// The verifier approves when the recovered address is the owner.
		recover := program.New().Mstore(input, 0).StaticCall(nil, common.BytesToAddress([]byte{1}), 0, 128, 0, 32).Op(vm.POP).Push(0).Op(vm.MLOAD).Push(owner).Op(vm.EQ)
		s.SetCode(poolAddress(t, 1), approveCode(continueIf(recover), types.ApproveExecutionAndPayment), tracing.CodeChangeUnspecified)
	})
	tx := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, tx, nil)
	assertSimulations(t, pool, 1)

	// Even an unrelated change must replay the prefix, not evict it.
	old := chain.CurrentBlock()
	accesses := bal.NewConstructionBlockAccessList()
	accesses.CodeChange(poolAddress(t, 4), 1, types.AddressToEIP7851Delegation(poolAddress(t, 2)))
	next := chain.extend(old, 101, nil, accesses, func(s *state.StateDB) {
		s.SetCode(poolAddress(t, 4), types.AddressToEIP7851Delegation(poolAddress(t, 2)), tracing.CodeChangeUnspecified)
	})
	pool.Reset(old, next)
	assertSimulations(t, pool, 1)
	assertLive(t, pool, tx, true)

	// The owner disabling its key fails the verifier.
	accesses = bal.NewConstructionBlockAccessList()
	accesses.CodeChange(owner, 1, types.AddressToEIP7851Delegation(poolAddress(t, 2)))
	last := chain.extend(next, 102, nil, accesses, func(s *state.StateDB) {
		s.SetCode(owner, types.AddressToEIP7851Delegation(poolAddress(t, 2)), tracing.CodeChangeUnspecified)
	})
	pool.Reset(next, last)
	assertSimulations(t, pool, 1)
	assertLive(t, pool, tx, false)
	assertReleased(t, other, poolAddress(t, 1))
	assertFramePoolConsistent(t, pool)
}

func TestResetExpiry(t *testing.T) {
	pool, chain, other := setupFramePool(t, 10, nil)
	deadline := uint64(101)
	tx := signedPoolTx(t, 1, 0, 0, 20, 2, &deadline, nil)
	addPoolTx(t, pool, tx, nil)
	assertSimulations(t, pool, 1)
	old := chain.CurrentBlock()
	next := chain.extend(old, deadline, nil, nil, nil)
	pool.Reset(old, next)
	assertSimulations(t, pool, 1)
	assertLive(t, pool, tx, true)
	last := chain.extend(next, deadline+1, nil, nil, nil)
	pool.Reset(next, last)
	assertSimulations(t, pool, 0)
	assertLive(t, pool, tx, false)
	assertReleased(t, other, poolAddress(t, 1))
	assertFramePoolConsistent(t, pool)
}

// A reorg changes the head nonce, but does not submit a displaced transaction.
func TestResetReorg(t *testing.T) {
	pool, chain, other := setupFramePool(t, 10, nil)
	tx := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, tx, nil)
	ancestor := chain.CurrentBlock()
	old := chain.extend(ancestor, 101, []*types.Transaction{tx}, nil, func(s *state.StateDB) {
		s.SetNonce(poolAddress(t, 1), 1, tracing.NonceChangeUnspecified)
	})
	pool.Reset(ancestor, old)
	assertLive(t, pool, tx, false)
	assertReleased(t, other, poolAddress(t, 1))
	discover, insert := subscribeEvents(t, pool, 1)
	pool.Reset(old, chain.extend(ancestor, 102, nil, nil, nil))
	assertNoEvent(t, discover, "unexpected discovery")
	assertNoEvent(t, insert, "unexpected re-insertion")
	assertLive(t, pool, tx, false)
	addPoolTx(t, pool, tx, nil)
	assertLive(t, pool, tx, true)
	assertFramePoolConsistent(t, pool)
}

// A Reset that cannot open the new head state leaves the pool at its last
// reconciled head. Admissions are refused until a later Reset succeeds, and that
// Reset revalidates the skipped interval although the caller moved past it.
func TestResetAfterFailedState(t *testing.T) {
	pool, chain, other := setupFramePool(t, 10, nil)
	valid := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
	invalidated := signedPoolTx(t, 2, 0, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, valid, nil)
	addPoolTx(t, pool, invalidated, nil)
	assertSimulations(t, pool, 2)
	old := chain.CurrentBlock()
	accesses := bal.NewConstructionBlockAccessList()
	accesses.NonceChange(poolAddress(t, 2), 1, 1)
	skipped := chain.extend(old, 101, nil, accesses, func(s *state.StateDB) {
		s.SetNonce(poolAddress(t, 2), 1, tracing.NonceChangeUnspecified)
	})
	next := chain.extend(skipped, 102, nil, bal.NewConstructionBlockAccessList(), nil)
	chain.lock.Lock()
	delete(chain.states, skipped.Root)
	chain.lock.Unlock()
	pool.Reset(old, skipped)
	assertSimulations(t, pool, 0)
	if head := pool.head.Load(); head != old {
		t.Fatalf("failed reset advanced the pool head to %d", head.Number)
	}
	fresh := signedPoolTx(t, 3, 0, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, fresh, ErrHeadChanged)
	assertSimulations(t, pool, 0)
	assertReleased(t, other, poolAddress(t, 3))

	pool.Reset(skipped, next)
	assertSimulations(t, pool, 2)
	if pool.Nonce(*invalidated.FrameSender()) != 1 {
		t.Fatal("Nonce did not fall back to new head state")
	}
	assertLive(t, pool, valid, true)
	assertLive(t, pool, invalidated, false)
	assertReleased(t, other, poolAddress(t, 2))
	addPoolTx(t, pool, fresh, nil)
	assertFramePoolConsistent(t, pool)
}

// An admission that arrives while a Reset is in flight waits for it and is
// judged at the new head, where the payer cannot cover it; at the old head it
// would have been accepted.
func TestAddDuringReset(t *testing.T) {
	pool, chain, _ := setupFramePool(t, 10, nil)
	existing := signedPoolTx(t, 1, 20, 0, 20, 3, nil, nil)
	late := signedPoolTx(t, 3, 20, 0, 21, 2, nil, nil)
	addPoolTx(t, pool, existing, nil)
	old := chain.CurrentBlock()
	balance := new(uint256.Int).Add(existing.FrameMaxFee(), late.FrameMaxFee())
	balance.Sub(balance, uint256.NewInt(1))
	accesses := bal.NewConstructionBlockAccessList()
	accesses.BalanceChange(1, poolAddress(t, 20), balance)
	next := chain.extend(old, 101, nil, accesses, func(s *state.StateDB) {
		s.SetBalance(poolAddress(t, 20), balance, tracing.BalanceChangeUnspecified)
	})
	entered, release := chain.pauseStateAt(next.Root)
	result, resetDone := make(chan error, 1), make(chan struct{})
	go func() { pool.Reset(old, next); close(resetDone) }()
	<-entered
	// The late admission passes its early checks and queues behind the Reset.
	var once sync.Once
	queued := make(chan struct{})
	pool.hasPendingAuth = func(common.Address) bool {
		once.Do(func() { close(queued) })
		return false
	}
	go func() { result <- pool.Add([]*types.Transaction{late}, true)[0] }()
	<-queued
	close(release)
	<-resetDone
	if err := <-result; !errors.Is(err, core.ErrInsufficientFunds) || errors.Is(err, txpool.ErrValidationExecuted) {
		t.Fatalf("admission during Reset: %v", err)
	}
	assertLive(t, pool, existing, true)
	assertFramePoolConsistent(t, pool)
}

// A transaction removed while a Reset revalidates the pool is neither removed
// again, when the new head no longer admits it, nor resurrected by its
// simulation result, when it does. The test reserver catches a second release.
func TestResetRemovalDuringRevalidation(t *testing.T) {
	for _, action := range []string{"clear", "close", "raise tip"} {
		for _, included := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/included=%v", action, included), func(t *testing.T) {
				pool, chain, other := setupFramePool(t, 10, nil)
				tx := signedPoolTx(t, 1, 0, 0, 20, 2, nil, nil)
				addPoolTx(t, pool, tx, nil)
				old := chain.CurrentBlock()
				next := chain.extend(old, 101, nil, nil, func(s *state.StateDB) {
					if included {
						s.SetNonce(poolAddress(t, 1), 1, tracing.NonceChangeUnspecified)
					}
				})
				entered, release := chain.pauseStateAt(next.Root)
				done := make(chan struct{})
				go func() {
					pool.Reset(old, next)
					close(done)
				}()
				<-entered // Reset took its snapshot of the pool.
				switch action {
				case "clear":
					pool.Clear()
				case "close":
					if err := pool.Close(); err != nil {
						t.Error(err)
					}
				case "raise tip":
					pool.SetGasTip(big.NewInt(3))
				}
				close(release)
				<-done
				assertLive(t, pool, tx, false)
				assertReleased(t, other, poolAddress(t, 1))
				assertFramePoolConsistent(t, pool)
			})
		}
	}
}

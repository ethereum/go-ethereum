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
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// extend creates either branch of a synthetic chain. Every snapshot has a unique
// root, including competing blocks at the same height.
func (c *testBlockChain) extend(parent *types.Header, timestamp uint64, change func(*state.StateDB), txs ...*types.Transaction) *types.Header {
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
	c.states[next.Root], c.head = statedb, next
	c.blocks[next.Hash()] = types.NewBlockWithHeader(next).WithBody(types.Body{Transactions: txs})
	return next
}

func assertSimulations(t *testing.T, p *FramePool, want uint64) {
	t.Helper()
	if got := p.simulations.Swap(0); got != want {
		t.Fatalf("prefix simulations: got %d, want %d", got, want)
	}
}

func TestResetValidation(t *testing.T) {
	sender, delegate := poolAddress(t, 1), poolAddress(t, 20)
	slot := common.HexToHash("0x42")
	deadline := uint64(110)
	code := approveCode(continueIf(program.New().Push(slot).Op(vm.SLOAD, vm.ISZERO)), types.ApproveExecutionAndPayment)
	for _, tc := range []struct {
		name   string
		change func(*state.StateDB)
	}{
		{"sender storage", func(s *state.StateDB) {
			s.SetState(sender, slot, common.HexToHash("0x01"))
		}},
		{"sender balance", func(s *state.StateDB) {
			s.SetBalance(sender, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
		}},
		{"sender code", func(s *state.StateDB) {
			s.SetCode(sender, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
		}},
		{"delegate code", func(s *state.StateDB) {
			s.SetCode(delegate, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
		}},
		{"expiry code", func(s *state.StateDB) {
			s.SetCode(params.FrameTxExpiryVerifier, []byte{byte(vm.STOP)}, tracing.CodeChangeUnspecified)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, chain, other := setupFramePool(t, 10, func(s *state.StateDB) {
				s.SetCode(sender, types.AddressToEIP7702Delegation(delegate), tracing.CodeChangeUnspecified)
				s.SetCode(delegate, code, tracing.CodeChangeUnspecified)
			})
			tx := signedPoolTx(t, 1, 0, 20, 2, &deadline, nil)
			addPoolTx(t, pool, tx, nil)
			old := chain.CurrentBlock()
			next := chain.extend(old, 101, func(s *state.StateDB) {
				// The code runs in the sender's storage context, not the delegate's.
				s.SetState(delegate, slot, common.HexToHash("0x01"))
			})
			pool.Reset(old, next)
			assertLive(t, pool, tx, true)
			pool.Reset(next, chain.extend(next, 102, tc.change))
			assertLive(t, pool, tx, false)
			assertReleased(t, other, sender)
			assertFramePoolConsistent(t, pool)
		})
	}
}

func TestFrameKeyedAccountRevalidation(t *testing.T) {
	account, signer := poolAddress(t, 2), poolAddress(t, 1)
	// Two words: verifier || k || left-padded signer address || padding.
	var words [64]byte
	copy(words[:], params.Secp256k1VerifierAddress[:])
	words[20] = 32
	copy(words[33:], signer[:])
	slot2 := params.DefaultAccountKeySlot
	slot2[31]++
	pool, chain, _ := setupFramePool(t, 10, func(s *state.StateDB) {
		s.SetCode(account, types.AddressToEIP7851Delegation(params.DefaultAccountAddress), tracing.CodeChangeUnspecified)
		s.SetState(account, params.DefaultAccountKeySlot, common.Hash(words[:32]))
		s.SetState(account, slot2, common.Hash(words[32:]))
	})
	// Authenticate the stored signer, not the sender address's ECDSA key.
	tx := signedPoolTx(t, 1, 0, 20, 2, nil, func(tx *types.FrameTx) { tx.Sender = account })
	addPoolTx(t, pool, tx, nil)
	old := chain.CurrentBlock()
	next := chain.extend(old, old.Time+1, func(s *state.StateDB) {
		s.SetState(account, slot2, common.Hash{})
	})
	pool.Reset(old, next)
	assertLive(t, pool, tx, false)
}

func TestResetExpiry(t *testing.T) {
	pool, chain, other := setupFramePool(t, 10, nil)
	deadline := uint64(101)
	tx := signedPoolTx(t, 1, 0, 20, 2, &deadline, nil)
	addPoolTx(t, pool, tx, nil)
	assertSimulations(t, pool, 1)
	old := chain.CurrentBlock()
	next := chain.extend(old, deadline, nil)
	pool.Reset(old, next)
	assertSimulations(t, pool, 1)
	assertLive(t, pool, tx, true)
	last := chain.extend(next, deadline+1, nil)
	pool.Reset(next, last)
	assertSimulations(t, pool, 0)
	assertLive(t, pool, tx, false)
	assertReleased(t, other, poolAddress(t, 1))
	assertFramePoolConsistent(t, pool)
}

// A reorg offers the frame transactions of the displaced blocks to the pool
// again: those the new branch has not included, in block order and no more
// than the pool has slots. Heads more than 64 blocks apart recover nothing.
func TestResetReorg(t *testing.T) {
	for _, apart := range []int{64, 65} {
		t.Run(fmt.Sprint(apart), func(t *testing.T) {
			pool, chain, _ := setupFramePool(t, 1, nil)
			included := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
			displaced := signedPoolTx(t, 2, 0, 20, 2, nil, nil)
			excess := signedPoolTx(t, 3, 0, 30, 3, nil, nil)
			ancestor := chain.CurrentBlock()
			old := chain.extend(ancestor, 101, nil, types.NewTx(&types.LegacyTx{}), included, displaced)
			for range apart - 1 {
				old = chain.extend(old, old.Time+1, nil)
			}
			old = chain.extend(old, old.Time+1, nil, excess)
			pool.Reset(ancestor, old)
			discover, insert := subscribeEvents(t, pool, 4)
			pool.Reset(old, chain.extend(ancestor, 102, func(s *state.StateDB) {
				s.SetNonce(poolAddress(t, 1), 1, tracing.NonceChangeUnspecified)
			}, included))
			assertLive(t, pool, displaced, apart == 64)
			assertLive(t, pool, included, false)
			assertLive(t, pool, excess, false)
			for _, events := range []chan core.NewTxsEvent{discover, insert} {
				if apart == 64 && (len(events) == 0 || (<-events).Txs[0] != displaced) {
					t.Fatal("recovered transaction not announced")
				}
				assertNoEvent(t, events, "unexpected event")
			}
			assertFramePoolConsistent(t, pool)
		})
	}
}

// A Reset that cannot open the new head state leaves the pool at its last
// reconciled head. Admissions are refused until a later Reset succeeds, and that
// Reset revalidates the skipped interval although the caller moved past it.
func TestResetAfterFailedState(t *testing.T) {
	pool, chain, other := setupFramePool(t, 10, nil)
	valid := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
	invalidated := signedPoolTx(t, 2, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, valid, nil)
	addPoolTx(t, pool, invalidated, nil)
	deadline := uint64(100)
	expiring := signedPoolTx(t, 4, 0, 20, 2, &deadline, nil)
	addPoolTx(t, pool, expiring, nil)
	assertSimulations(t, pool, 3)
	old := chain.CurrentBlock()
	skipped := chain.extend(old, 101, func(s *state.StateDB) {
		s.SetNonce(poolAddress(t, 2), 1, tracing.NonceChangeUnspecified)
	})
	next := chain.extend(skipped, 102, nil)
	chain.lock.Lock()
	delete(chain.states, skipped.Root)
	chain.lock.Unlock()
	pool.Reset(old, skipped)
	assertSimulations(t, pool, 0)
	assertLive(t, pool, expiring, false)
	assertReleased(t, other, poolAddress(t, 4))
	if head := pool.head.Load(); head != old {
		t.Fatalf("failed reset advanced the pool head to %d", head.Number)
	}
	fresh := signedPoolTx(t, 3, 0, 20, 2, nil, nil)
	addPoolTx(t, pool, fresh, ErrHeadChanged)
	assertSimulations(t, pool, 0)
	assertReleased(t, other, poolAddress(t, 3))

	pool.Reset(skipped, next)
	assertSimulations(t, pool, 2)
	if pool.head.Load() != next || pool.Nonce(*invalidated.FrameSender()) != 1 {
		t.Fatal("head or nonce not taken from the new head state")
	}
	assertLive(t, pool, valid, true)
	assertLive(t, pool, invalidated, false)
	assertReleased(t, other, poolAddress(t, 2))
	addPoolTx(t, pool, fresh, nil)
	assertFramePoolConsistent(t, pool)
}

// Admissions that arrive while a Reset is in flight wait for it and are judged
// at the new head, where the nonce of one is taken and the block gas limit is
// below the other; at the old head both would have been accepted.
func TestAddDuringReset(t *testing.T) {
	pool, chain, _ := setupFramePool(t, 10, nil)
	stale := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
	oversized := signedPoolTx(t, 2, 0, 20, 2, nil, func(tx *types.FrameTx) { tx.Frames[1].GasLimits.Execution++ })
	old := chain.CurrentBlock()
	next := chain.extend(old, 101, func(s *state.StateDB) {
		s.SetNonce(poolAddress(t, 1), 1, tracing.NonceChangeUnspecified)
	})
	next.GasLimit = oversized.Gas() - 1
	entered, release := chain.pauseStateAt(next.Root)
	var wg sync.WaitGroup
	wg.Go(func() { pool.Reset(old, next) })
	<-entered
	// The late admissions pass their early checks and queue behind the Reset.
	queued := make(chan struct{}, 4) // Also signalled at commit, if reached.
	pool.hasPendingAuth = func(common.Address) bool {
		queued <- struct{}{}
		return false
	}
	for tx, want := range map[*types.Transaction]error{stale: core.ErrNonceTooLow, oversized: txpool.ErrGasLimit} {
		wg.Go(func() {
			if err := pool.Add([]*types.Transaction{tx}, true)[0]; !errors.Is(err, want) || errors.Is(err, txpool.ErrValidationExecuted) {
				t.Errorf("admission during Reset: %v, want unmarked %v", err, want)
			}
		})
	}
	<-queued
	<-queued
	close(release)
	wg.Wait()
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
				tx := signedPoolTx(t, 1, 0, 20, 2, nil, nil)
				addPoolTx(t, pool, tx, nil)
				old := chain.CurrentBlock()
				next := chain.extend(old, 101, func(s *state.StateDB) {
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

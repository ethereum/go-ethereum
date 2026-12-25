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

package speculative

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// TestApplyShared applies a shared result in two blocks, at two positions.
// Each block gets the result's entries at the transaction's index in that
// block, with the fee recipient's balance after the block's credit, and keeps
// them when the other block applies the result; the result keeps its access
// list as the execution recorded it.
func TestApplyShared(t *testing.T) {
	var (
		coinbase = common.Address{0xcb}
		contract = common.Address{0xc0}
		slot     = common.Hash{1}
	)
	list := bal.NewConstructionBlockAccessList()
	list.StorageWrite(1, contract, slot, common.Hash{2})
	list.BalanceChange(1, coinbase, uint256.NewInt(7)) // the balance where the execution ran
	recorded := list.ToEncodingObj().Hash()
	r := &Result{AccessList: list, fee: uint256.NewInt(5)}
	r.Share()
	check := func(pos int, have *bal.ConstructionBlockAccessList) {
		index := uint32(pos + 1)
		if writes := have.Accounts[contract].StorageWrites[slot]; len(writes) != 1 || writes[index] != (common.Hash{2}) {
			t.Errorf("position %d: storage writes %v, want the value at %d", pos, writes, index)
		}
		want := uint256.NewInt(uint64(pos) + 5)
		if changes := have.Accounts[coinbase].BalanceChanges; len(changes) != 1 || changes[index] == nil || !changes[index].Eq(want) {
			t.Errorf("position %d: the fee recipient's balance changes %v, want %v at %d", pos, changes, want, index)
		}
	}
	var first *bal.ConstructionBlockAccessList
	for _, pos := range []int{3, 8} {
		sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		if err != nil {
			t.Fatal(err)
		}
		sdb.AddBalance(coinbase, uint256.NewInt(uint64(pos)), tracing.BalanceChangeUnspecified)
		sdb.SetTxContext(common.Hash{}, pos, uint32(pos+1))
		have := r.Apply(sdb, coinbase, params.Rules{IsAmsterdam: true})
		if r.AccessList != list {
			t.Fatalf("position %d: applying the shared result replaced its access list", pos)
		}
		if have == list {
			t.Fatalf("position %d: the block got the result's own access list", pos)
		}
		check(pos, have)
		if first == nil {
			first = have
		}
	}
	check(3, first) // after the second block applied the result
	if list.ToEncodingObj().Hash() != recorded {
		t.Errorf("applying the shared result changed its access list:\n%s", list.PrettyPrint())
	}
}

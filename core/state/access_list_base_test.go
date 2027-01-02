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

package state

import (
	"math/rand"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// prepareInserting is Prepare as it was before the precompiles became a shared
// base set: every precompile is inserted into the access list one by one. It is
// the reference the base set is compared against.
func prepareInserting(s *StateDB, rules params.Rules, sender, coinbase common.Address, dst *common.Address, precompiles []common.Address, list types.AccessList) {
	al := newAccessList(3 + len(precompiles) + len(list))
	s.accessList = al

	al.AddAddress(sender)
	if dst != nil {
		al.AddAddress(*dst)
	}
	for _, addr := range precompiles {
		al.AddAddress(addr)
	}
	for _, el := range list {
		al.AddAddress(el.Address)
		for _, key := range el.StorageKeys {
			al.AddSlot(el.Address, key)
		}
	}
	if rules.IsShanghai {
		al.AddAddress(coinbase)
	}
}

// TestAccessListBaseMatchesInserting applies the same random sequence of access
// list operations, snapshots and reverts to a state prepared with the shared
// precompile set and to one prepared by inserting every precompile, and checks
// that they never differ: not in what they report, and not in the journal
// entries they create (which depend on what AddAddress and AddSlot return).
func TestAccessListBaseMatchesInserting(t *testing.T) {
	var short []common.Address
	for i := range 18 {
		short = append(short, common.BytesToAddress([]byte{byte(i + 1)}))
	}
	t.Run("short", func(t *testing.T) { testAccessListBase(t, short) })

	// A chain may list a precompile that is not a short address. The set must
	// still be exact then.
	mixed := append(slices.Clone(short), common.Address{0x77, 0x01, 0x02})
	t.Run("mixed", func(t *testing.T) { testAccessListBase(t, mixed) })
}

func testAccessListBase(t *testing.T, pre []common.Address) {
	var (
		rules    = params.Rules{IsEIP2929: true, IsShanghai: true}
		sender   = common.Address{0xaa}
		coinbase = common.Address{0xbb}
		dst      = common.Address{0xcc}
		pool     []common.Address
		slots    []common.Hash
	)
	pool = append(pool, pre...)
	pool = append(pool, sender, coinbase, dst, common.Address{0x01, 0x02}, common.Address{0x03, 0x04}, common.Address{0x05, 0x06})
	for i := range 5 {
		slots = append(slots, common.Hash{byte(i + 1)})
	}
	for seed := range int64(300) {
		var (
			rnd = rand.New(rand.NewSource(seed))
			// The transaction's own access list names a precompile with slots, a
			// precompile without, and an ordinary address.
			txList = types.AccessList{
				{Address: pre[1], StorageKeys: []common.Hash{slots[0]}},
				{Address: pre[2], StorageKeys: []common.Hash{slots[3]}},
				{Address: pre[4]},
				{Address: pool[len(pre)+4], StorageKeys: []common.Hash{slots[1], slots[2]}},
			}
		)
		have, _ := New(types.EmptyRootHash, NewDatabaseForTesting())
		want, _ := New(types.EmptyRootHash, NewDatabaseForTesting())
		have.Prepare(rules, sender, coinbase, &dst, pre, txList)
		prepareInserting(want, rules, sender, coinbase, &dst, pre, txList)

		var snaps []int
		for step := 0; step < 200; step++ {
			addr, slot := pool[rnd.Intn(len(pool))], slots[rnd.Intn(len(slots))]
			switch op := rnd.Intn(10); {
			case op < 3:
				have.AddAddressToAccessList(addr)
				want.AddAddressToAccessList(addr)
			case op < 6:
				have.AddSlotToAccessList(addr, slot)
				want.AddSlotToAccessList(addr, slot)
			case op < 8:
				snaps = append(snaps, have.Snapshot())
				if id := want.Snapshot(); id != snaps[len(snaps)-1] {
					t.Fatalf("seed %d step %d: snapshot ids differ: %d != %d", seed, step, snaps[len(snaps)-1], id)
				}
			case len(snaps) > 0:
				i := rnd.Intn(len(snaps))
				have.RevertToSnapshot(snaps[i])
				want.RevertToSnapshot(snaps[i])
				snaps = snaps[:i]
			}
			if h, w := len(have.journal.entries), len(want.journal.entries); h != w {
				t.Fatalf("seed %d step %d: journal length %d, want %d", seed, step, h, w)
			}
			if h, w := have.AddressInAccessList(addr), want.AddressInAccessList(addr); h != w {
				t.Fatalf("seed %d step %d: address %x in list %v, want %v", seed, step, addr, h, w)
			}
			ha, hs := have.SlotInAccessList(addr, slot)
			wa, ws := want.SlotInAccessList(addr, slot)
			if ha != wa || hs != ws {
				t.Fatalf("seed %d step %d: slot %x of %x in list (%v, %v), want (%v, %v)", seed, step, slot, addr, ha, hs, wa, ws)
			}
		}
		// Compare everything, also through a copy of the state.
		cpy := have.Copy()
		for _, a := range pool {
			for _, s := range slots {
				wa, ws := want.SlotInAccessList(a, s)
				if ha, hs := have.SlotInAccessList(a, s); ha != wa || hs != ws {
					t.Fatalf("seed %d: final slot %x of %x (%v, %v), want (%v, %v)", seed, s, a, ha, hs, wa, ws)
				}
				if ca, cs := cpy.SlotInAccessList(a, s); ca != wa || cs != ws {
					t.Fatalf("seed %d: copied slot %x of %x (%v, %v), want (%v, %v)", seed, s, a, ca, cs, wa, ws)
				}
			}
			if have.AddressInAccessList(a) != want.AddressInAccessList(a) {
				t.Fatalf("seed %d: final address %x differs", seed, a)
			}
		}
	}
}

// TestPrecompileSetFollowsTheList checks that the set reused between
// transactions follows the list it is given, also when the caller changes its
// slice in place.
func TestPrecompileSetFollowsTheList(t *testing.T) {
	var (
		rules    = params.Rules{IsEIP2929: true, IsShanghai: true}
		sender   = common.Address{0xaa}
		coinbase = common.Address{0xbb}
		a, b, c  = common.Address{1}, common.Address{2}, common.Address{3}
	)
	s, _ := New(types.EmptyRootHash, NewDatabaseForTesting())

	list := []common.Address{a, b}
	s.Prepare(rules, sender, coinbase, nil, list, nil)
	if !s.AddressInAccessList(a) || !s.AddressInAccessList(b) || s.AddressInAccessList(c) {
		t.Fatal("first transaction: wrong precompile set")
	}
	list[1] = c // same slice, same length, different content
	s.Prepare(rules, sender, coinbase, nil, list, nil)
	if !s.AddressInAccessList(a) || s.AddressInAccessList(b) || !s.AddressInAccessList(c) {
		t.Fatal("after changing the slice in place: stale precompile set")
	}
	s.Prepare(rules, sender, coinbase, nil, nil, nil)
	if s.AddressInAccessList(a) || s.AddressInAccessList(c) {
		t.Fatal("without precompiles: stale precompile set")
	}
}

// TestSharedPrecompileSetConcurrent runs Prepare from many goroutines with two
// different precompile lists, so the shared set is replaced all the time. Every
// state must still see exactly the list it was given.
func TestSharedPrecompileSetConcurrent(t *testing.T) {
	var (
		rules    = params.Rules{IsEIP2929: true, IsShanghai: true}
		sender   = common.Address{0xaa}
		coinbase = common.Address{0xbb}
		a        = []common.Address{{0x01}, {0x02}, {0x03}}
		b        = []common.Address{{0x01}, {0x04}, {0x77, 0x05}}
	)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, _ := New(types.EmptyRootHash, NewDatabaseForTesting())
			for i := range 2000 {
				list, other := a, b
				if (i+g)%2 == 1 {
					list, other = b, a
				}
				s.Prepare(rules, sender, coinbase, nil, list, nil)
				for _, addr := range list {
					if !s.AddressInAccessList(addr) {
						t.Errorf("%x missing from its own list", addr)
						return
					}
				}
				for _, addr := range other {
					if !slices.Contains(list, addr) && s.AddressInAccessList(addr) {
						t.Errorf("%x only belongs to the other list", addr)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

// Copyright 2020 The go-ethereum Authors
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
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
)

type accessList struct {
	// addresses holds the addresses added on top of base, mapped to the index of
	// their slots, or -1 if they have none. An address of base is only present
	// here while it has at least one slot.
	addresses map[common.Address]int
	slots     []map[common.Hash]struct{}

	// base holds the addresses that are warm in every transaction (the
	// precompiles). It is shared between access lists and must not be modified.
	base map[common.Address]struct{}

	// baseShort is true if every address of base is a short one (see
	// isShortAddress), which lets inBase skip the lookup for all other addresses.
	baseShort bool
}

// inBase reports whether the address is warm from the start of the transaction.
func (al *accessList) inBase(address common.Address) bool {
	if al.baseShort && !isShortAddress(address) {
		return false
	}
	_, ok := al.base[address]
	return ok
}

// isShortAddress reports whether the address fits in 16 bits, as the precompiles
// do. Almost every other address is rejected by this check alone.
func isShortAddress(address common.Address) bool {
	return binary.BigEndian.Uint64(address[0:8])|binary.BigEndian.Uint64(address[8:16])|uint64(binary.BigEndian.Uint16(address[16:18])) == 0
}

// ContainsAddress returns true if the address is in the access list.
func (al *accessList) ContainsAddress(address common.Address) bool {
	if _, ok := al.addresses[address]; ok {
		return true
	}
	return al.inBase(address)
}

// Contains checks if a slot within an account is present in the access list, returning
// separate flags for the presence of the account and the slot respectively.
func (al *accessList) Contains(address common.Address, slot common.Hash) (addressPresent bool, slotPresent bool) {
	idx, ok := al.addresses[address]
	if !ok {
		// no such address, or a base address, and hence zero slots
		return al.inBase(address), false
	}
	if idx == -1 {
		// address yes, but no slots
		return true, false
	}
	_, slotPresent = al.slots[idx][slot]
	return true, slotPresent
}

// newAccessList returns an access list with room for n addresses.
func newAccessList(n int) *accessList {
	return &accessList{
		addresses: make(map[common.Address]int, n),
	}
}

// Copy creates an independent copy of an accessList.
func (al *accessList) Copy() *accessList {
	cp := &accessList{
		addresses: maps.Clone(al.addresses),
		slots:     make([]map[common.Hash]struct{}, len(al.slots)),
		base:      al.base,
		baseShort: al.baseShort,
	}
	for i, slotMap := range al.slots {
		cp.slots[i] = maps.Clone(slotMap)
	}
	return cp
}

// AddAddress adds an address to the access list, and returns 'true' if the operation
// caused a change (addr was not previously in the list).
func (al *accessList) AddAddress(address common.Address) bool {
	if _, present := al.addresses[address]; present || al.inBase(address) {
		return false
	}
	al.addresses[address] = -1
	return true
}

// AddSlot adds the specified (addr, slot) combo to the access list.
// Return values are:
// - address added
// - slot added
// For any 'true' value returned, a corresponding journal entry must be made.
func (al *accessList) AddSlot(address common.Address, slot common.Hash) (addrChange bool, slotChange bool) {
	idx, addrPresent := al.addresses[address]
	if !addrPresent || idx == -1 {
		// Address not present, or addr present but no slots there
		addrChange = !addrPresent && !al.inBase(address)
		al.addresses[address] = len(al.slots)
		slotmap := map[common.Hash]struct{}{slot: {}}
		al.slots = append(al.slots, slotmap)
		return addrChange, true
	}
	// There is already an (address,slot) mapping
	slotmap := al.slots[idx]
	if _, ok := slotmap[slot]; !ok {
		slotmap[slot] = struct{}{}
		// Journal add slot change
		return false, true
	}
	// No changes required
	return false, false
}

// DeleteSlot removes an (address, slot)-tuple from the access list.
// This operation needs to be performed in the same order as the addition happened.
// This method is meant to be used  by the journal, which maintains ordering of
// operations.
func (al *accessList) DeleteSlot(address common.Address, slot common.Hash) {
	idx, addrOk := al.addresses[address]
	// There are two ways this can fail
	if !addrOk {
		panic("reverting slot change, address not present in list")
	}
	slotmap := al.slots[idx]
	delete(slotmap, slot)
	// If that was the last (first) slot, remove it
	// Since additions and rollbacks are always performed in order,
	// we can delete the item without worrying about screwing up later indices
	if len(slotmap) == 0 {
		al.slots = al.slots[:idx]
		if al.inBase(address) {
			delete(al.addresses, address)
		} else {
			al.addresses[address] = -1
		}
	}
}

// DeleteAddress removes an address from the access list. This operation
// needs to be performed in the same order as the addition happened.
// This method is meant to be used  by the journal, which maintains ordering of
// operations.
func (al *accessList) DeleteAddress(address common.Address) {
	delete(al.addresses, address)
}

// Equal returns true if the two access lists are identical
func (al *accessList) Equal(other *accessList) bool {
	if !maps.Equal(al.base, other.base) || !maps.Equal(al.addresses, other.addresses) {
		return false
	}
	return slices.EqualFunc(al.slots, other.slots, maps.Equal)
}

// PrettyPrint prints the contents of the access list in a human-readable form
func (al *accessList) PrettyPrint() string {
	out := new(strings.Builder)
	sortedAddrs := slices.Collect(maps.Keys(al.addresses))
	for addr := range al.base {
		if _, ok := al.addresses[addr]; !ok {
			sortedAddrs = append(sortedAddrs, addr)
		}
	}
	slices.SortFunc(sortedAddrs, common.Address.Cmp)
	for _, addr := range sortedAddrs {
		idx, ok := al.addresses[addr]
		if !ok {
			idx = -1
		}
		fmt.Fprintf(out, "%#x : (idx %d)\n", addr, idx)
		if idx >= 0 {
			slotmap := al.slots[idx]
			for h := range slotmap {
				fmt.Fprintf(out, "    %#x\n", h)
			}
		}
	}
	return out.String()
}

// precompileEntry is a list of precompile addresses and the set built from it.
// An entry is never modified after it is published.
type precompileEntry struct {
	list  []common.Address
	set   map[common.Address]struct{}
	short bool // all addresses are short
}

// lastPrecompiles is the entry built for the most recent precompile list.
var lastPrecompiles atomic.Pointer[precompileEntry]

// sharedPrecompileSet returns the set of the given precompile addresses. The set
// is shared by every state and reused for as long as the list is the same, which
// saves inserting every precompile into a new map for each transaction. The list
// is compared by content, so a caller changing its slice in place gets a new set.
func sharedPrecompileSet(precompiles []common.Address) (map[common.Address]struct{}, bool) {
	if len(precompiles) == 0 {
		return nil, false
	}
	if e := lastPrecompiles.Load(); e != nil && slices.Equal(e.list, precompiles) {
		return e.set, e.short
	}
	var (
		set   = make(map[common.Address]struct{}, len(precompiles))
		short = true
	)
	for _, addr := range precompiles {
		set[addr] = struct{}{}
		short = short && isShortAddress(addr)
	}
	lastPrecompiles.Store(&precompileEntry{list: slices.Clone(precompiles), set: set, short: short})
	return set, short
}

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

package parallel

import (
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
)

// HeaderReads records which block context values an execution read, of those
// a block built later on the same parent may have differently: the time, the
// randomness, the slot number and the gas limit. A later build can apply the
// execution only if those it read are the same.
type HeaderReads uint8

const (
	ReadTime     HeaderReads = 1 << iota // TIMESTAMP
	ReadRandom                           // PREVRANDAO, DIFFICULTY before the merge
	ReadSlot                             // SLOTNUM (EIP-7843)
	ReadGasLimit                         // GASLIMIT
)

var headerOps = [256]HeaderReads{
	vm.TIMESTAMP:  ReadTime,
	vm.PREVRANDAO: ReadRandom,
	vm.SLOTNUM:    ReadSlot,
	vm.GASLIMIT:   ReadGasLimit,
}

// hooks returns tracing hooks adding the header values an execution reads to
// h.
func (h *HeaderReads) hooks() *tracing.Hooks {
	return &tracing.Hooks{OnOpcode: func(_ uint64, op byte, _, _ uint64, _ tracing.OpContext, _ []byte, _ int, _ error) {
		*h |= headerOps[op]
	}}
}

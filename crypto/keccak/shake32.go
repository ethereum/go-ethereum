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

package keccak

import "hash"

// NewShakeCapacity returns a SHAKE sponge over Keccak-f[1600] with the given
// capacity in bits, used as a fixed-length hash with a 32-byte output. Sum
// squeezes the first 32 output bytes. A capacity of 512 is SHAKE256 truncated
// to 32 bytes; a capacity of 320 gives a rate of 160 bytes.
func NewShakeCapacity(capacityBits int) hash.Hash {
	if capacityBits <= 0 || capacityBits >= 1600 || capacityBits%64 != 0 {
		panic("keccak: invalid sponge capacity")
	}
	return &state{rate: (1600 - capacityBits) / 8, outputLen: 32, dsbyte: dsbyteShake}
}

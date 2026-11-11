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

package txpool

import "math/big"

// ReachBaseFee returns the lowest fee cap at most the given number of fee jumps
// below a base fee, a jump being a factor of 1.125: the smallest integer at or
// above baseFee / 1.125^jumps. A jump is about the most the base fee can rise in
// one block, an eighth, so after a head with a base fee, the next block pays at
// least about one jump below the base fee it has on the head, whether it is
// built on the head or on the head's parent. A nil base fee, as before EIP-1559,
// gives nil.
func ReachBaseFee(baseFee *big.Int, jumps uint8) *big.Int {
	if baseFee == nil {
		return nil
	}
	// baseFee * 8^jumps / 9^jumps, rounded up
	den := new(big.Int).Exp(big.NewInt(9), big.NewInt(int64(jumps)), nil)
	num := new(big.Int).Lsh(baseFee, 3*uint(jumps))
	num.Add(num, den)
	num.Sub(num, big.NewInt(1))
	return num.Quo(num, den)
}

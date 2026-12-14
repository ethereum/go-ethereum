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

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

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

// Fees are the base fee and the blob fee of a block, nil where it has none.
type Fees struct {
	BaseFee *big.Int
	BlobFee *big.Int
}

// LowestFees returns the lowest fees that the blocks from the next one to the
// given number of blocks after it can have, the next block alone at 0: one pair
// with the next block built on head, and one with it built on head's parent in
// head's place, if its proposer reorgs head out. Each block is taken as empty,
// which lowers its child's fees the most. Such a block can include a
// transaction only if its fee caps reach both fees of one of the pairs.
//
// A fee is nil where one of these blocks has none: the base fee on head's
// parent at a head before London, and the blob fees where head has none or no
// blobs are allowed. The base fees are exact. The blob fees use the blob fee
// rules and parameters at head's time, as eip4844.CalcNextBlobFee does, so they
// can be off at the heads just before a change of either. Under these rules,
// they are exact up to the block after the next one. Further on, they take each
// block to lower the excess blob gas by the target, the most a block can, so
// they are lower bounds where EIP-7918's reserve price keeps the excess up.
func LowestFees(config *params.ChainConfig, head *types.Header, blocks uint64) [2]Fees {
	var (
		next  = nextBlocks(config, head)
		blobs = head.ExcessBlobGas != nil && eip4844.MaxBlobsPerBlock(config, head.Time) > 0
		fees  [2]Fees
	)
	if blobs {
		excess := eip4844.CalcExcessBlobGas(config, head, head.Time)
		next[0].ExcessBlobGas = &excess
		next[1].ExcessBlobGas = head.ExcessBlobGas
	}
	for i, block := range next {
		fees[i].BaseFee = lowestBaseFee(config, block, blocks)
		if blobs {
			fees[i].BlobFee = lowestBlobFee(config, block, head.Time, blocks)
		}
	}
	return fees
}

// LowestBaseFee returns the lower of the two base fees of LowestFees, or nil if
// either is nil, as a block without a base fee can include any fee cap. That is
// nil at a head before London, where a block replacing head has no base fee.
//
// No block from the next one up to the given one can include a fee cap below
// the value.
func LowestBaseFee(config *params.ChainConfig, head *types.Header, blocks uint64) *big.Int {
	next := nextBlocks(config, head)
	onHead, onParent := lowestBaseFee(config, next[0], blocks), lowestBaseFee(config, next[1], blocks)
	if onHead == nil || onParent == nil {
		return nil
	}
	if onParent.Cmp(onHead) < 0 {
		return onParent
	}
	return onHead
}

// nextBlocks returns the next block's number, gas limit and base fee, built on
// head and built on head's parent in head's place.
func nextBlocks(config *params.ChainConfig, head *types.Header) [2]*types.Header {
	next := [2]*types.Header{
		{Number: new(big.Int).Add(head.Number, common.Big1), GasLimit: head.GasLimit},
		{Number: head.Number, GasLimit: head.GasLimit, BaseFee: head.BaseFee},
	}
	if config.IsLondon(next[0].Number) {
		next[0].BaseFee = eip1559.CalcBaseFee(config, head)
	}
	return next
}

// lowestBaseFee returns the lowest base fee that the blocks from next to the
// given number of blocks after it can have, each block empty, or nil if next
// has none.
func lowestBaseFee(config *params.ChainConfig, next *types.Header, blocks uint64) *big.Int {
	if next.BaseFee == nil {
		return nil
	}
	fee, number := next.BaseFee, next.Number
	for ; blocks > 0; blocks-- {
		lower := eip1559.CalcBaseFee(config, &types.Header{Number: number, GasLimit: next.GasLimit, BaseFee: fee})
		if lower.Cmp(fee) == 0 {
			break // An eighth of a base fee under 8 rounds down to nothing
		}
		fee, number = lower, new(big.Int).Add(number, common.Big1)
	}
	return fee
}

// lowestBlobFee returns the lowest blob fee a block can have the given number
// of blocks after next, with the blob fee rules at the given time: exact for
// next and its child if next is empty of blobs, and further on, each block a
// target lower in excess blob gas.
func lowestBlobFee(config *params.ChainConfig, next *types.Header, time uint64, blocks uint64) *big.Int {
	excess := *next.ExcessBlobGas
	if blocks > 0 {
		empty := &types.Header{BaseFee: next.BaseFee, ExcessBlobGas: next.ExcessBlobGas, BlobGasUsed: new(uint64)}
		excess = eip4844.CalcExcessBlobGas(config, empty, time)

		target := uint64(eip4844.TargetBlobsPerBlock(config, time)) * params.BlobTxBlobGasPerBlob
		if target > 0 && excess/target < blocks-1 {
			excess = 0
		} else {
			excess -= (blocks - 1) * target
		}
	}
	return eip4844.CalcBlobFee(config, &types.Header{Time: time, ExcessBlobGas: &excess})
}

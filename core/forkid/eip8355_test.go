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

package forkid

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

func TestEIP8355ForkID(t *testing.T) {
	genesisTime := uint64(1_800_000_000)
	activation := genesisTime + 10
	genesis := types.NewBlockWithHeader(&types.Header{Time: genesisTime})
	config := &params.ChainConfig{LondonBlock: new(big.Int), OsakaTime: &genesisTime}
	baseline := NewID(config, genesis, 0, activation-1)
	config.EIP8355Time = &activation
	before := NewID(config, genesis, 0, activation-1)
	if before.Hash != baseline.Hash || before.Next != activation {
		t.Fatalf("before activation: have %v, want hash %x and next %d", before, baseline.Hash, activation)
	}
	at := NewID(config, genesis, 0, activation)
	if at.Hash == baseline.Hash || at.Next != 0 {
		t.Fatalf("at activation: have %v, want changed checksum and no next fork", at)
	}
	if after := NewID(config, genesis, 0, activation+1); after != at {
		t.Fatalf("after activation: have %v, want %v", after, at)
	}
}

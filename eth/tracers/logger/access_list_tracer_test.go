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

package logger

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestNewAccessListTracerExcludedAddress(t *testing.T) {
	excluded := common.HexToAddress("0x2222222222222222222222222222222222222222")
	slot := common.HexToHash("0x01")
	prelude := types.AccessList{{
		Address:     excluded,
		StorageKeys: []common.Hash{slot},
	}}
	excl := map[common.Address]struct{}{excluded: {}}
	tracer := NewAccessListTracer(prelude, excl)
	got := tracer.AccessList()
	if len(got) != 0 {
		t.Fatalf("excluded prelude address must not contribute tuples, got %+v", got)
	}
}

func TestNewAccessListTracerFromPreviousKeepsExcludedSlots(t *testing.T) {
	excluded := common.HexToAddress("0x2222222222222222222222222222222222222222")
	excludedNoSlots := common.HexToAddress("0x3333333333333333333333333333333333333333")
	other := common.HexToAddress("0x4444444444444444444444444444444444444444")
	slot := common.HexToHash("0x01")
	prev := types.AccessList{
		{Address: excluded, StorageKeys: []common.Hash{slot}},
		{Address: excludedNoSlots, StorageKeys: []common.Hash{}},
		{Address: other, StorageKeys: []common.Hash{slot}},
	}
	excl := map[common.Address]struct{}{excluded: {}, excludedNoSlots: {}}
	got := NewAccessListTracerFromPrevious(prev, excl).AccessList()
	want := types.AccessList{
		{Address: excluded, StorageKeys: []common.Hash{slot}},
		{Address: other, StorageKeys: []common.Hash{slot}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Address != want[i].Address || len(got[i].StorageKeys) != len(want[i].StorageKeys) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
}

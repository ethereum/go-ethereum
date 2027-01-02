// Copyright 2024 The go-ethereum Authors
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

package override

import (
	"errors"
	"maps"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/triedb"
)

type precompileContract struct{}

func (p *precompileContract) RequiredGas(input []byte) uint64 { return 0 }

func (p *precompileContract) Run(input []byte) ([]byte, error) { return nil, nil }

func (p *precompileContract) Name() string {
	panic("implement me")
}

func TestStateOverrideMovePrecompile(t *testing.T) {
	db := state.NewDatabase(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil), nil)
	statedb, err := state.New(types.EmptyRootHash, db)
	if err != nil {
		t.Fatalf("failed to create statedb: %v", err)
	}
	precompiles := map[common.Address]vm.PrecompiledContract{
		common.BytesToAddress([]byte{0x1}): &precompileContract{},
		common.BytesToAddress([]byte{0x2}): &precompileContract{},
	}
	bytes2Addr := func(b []byte) *common.Address {
		a := common.BytesToAddress(b)
		return &a
	}
	var testSuite = []struct {
		overrides           StateOverride
		expectedPrecompiles map[common.Address]struct{}
		fail                bool
	}{
		{
			overrides: StateOverride{
				common.BytesToAddress([]byte{0x1}): {
					Code:             hex2Bytes("0xff"),
					MovePrecompileTo: bytes2Addr([]byte{0x2}),
				},
				common.BytesToAddress([]byte{0x2}): {
					Code: hex2Bytes("0x00"),
				},
			},
			// 0x2 has already been touched by the moveTo.
			fail: true,
		}, {
			overrides: StateOverride{
				common.BytesToAddress([]byte{0x1}): {
					Code:             hex2Bytes("0xff"),
					MovePrecompileTo: bytes2Addr([]byte{0xff}),
				},
				common.BytesToAddress([]byte{0x3}): {
					Code:             hex2Bytes("0x00"),
					MovePrecompileTo: bytes2Addr([]byte{0xfe}),
				},
			},
			// 0x3 is not a precompile.
			fail: true,
		}, {
			overrides: StateOverride{
				common.BytesToAddress([]byte{0x1}): {
					Code:             hex2Bytes("0xff"),
					MovePrecompileTo: bytes2Addr([]byte{0xff}),
				},
				common.BytesToAddress([]byte{0x2}): {
					Code:             hex2Bytes("0x00"),
					MovePrecompileTo: bytes2Addr([]byte{0xfe}),
				},
			},
			expectedPrecompiles: map[common.Address]struct{}{common.BytesToAddress([]byte{0xfe}): {}, common.BytesToAddress([]byte{0xff}): {}},
		},
	}

	for i, tt := range testSuite {
		cpy := maps.Clone(precompiles)
		// Apply overrides
		err := tt.overrides.Apply(statedb, cpy)
		if tt.fail {
			if err == nil {
				t.Errorf("test %d: want error, have nothing", i)
			}
			continue
		}
		if err != nil {
			t.Errorf("test %d: want no error, have %v", i, err)
			continue
		}
		// Precompile keys
		if len(cpy) != len(tt.expectedPrecompiles) {
			t.Errorf("test %d: precompile mismatch, want %d, have %d", i, len(tt.expectedPrecompiles), len(cpy))
		}
		for k := range tt.expectedPrecompiles {
			if _, ok := cpy[k]; !ok {
				t.Errorf("test %d: precompile not found: %s", i, k.String())
			}
		}
	}
}

func TestStateOverrideConflictingStorage(t *testing.T) {
	db := state.NewDatabase(triedb.NewDatabase(rawdb.NewMemoryDatabase(), nil), nil)
	statedb, err := state.New(types.EmptyRootHash, db)
	if err != nil {
		t.Fatal(err)
	}
	overrides := StateOverride{
		common.Address{}: {State: map[common.Hash]common.Hash{}, StateDiff: map[common.Hash]common.Hash{}},
	}
	err = overrides.Apply(statedb, nil)
	var rpcErr rpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32602 {
		t.Fatalf("want RPC error -32602, have %v", err)
	}
}

func TestBlockOverridesUnsupported(t *testing.T) {
	for _, tt := range []struct {
		name      string
		overrides BlockOverrides
	}{
		{"beaconRoot", BlockOverrides{BeaconRoot: &common.Hash{}}},
		{"withdrawals", BlockOverrides{Withdrawals: &types.Withdrawals{{Index: 1, Amount: 1}}}},
		{"empty withdrawals", BlockOverrides{Withdrawals: &types.Withdrawals{}}},
	} {
		err := tt.overrides.Apply(&vm.BlockContext{}, nil, nil)
		var rpcErr rpc.Error
		if !errors.As(err, &rpcErr) {
			t.Errorf("%s: want rpc error, have %v", tt.name, err)
			continue
		}
		if code := rpcErr.ErrorCode(); code != -32602 {
			t.Errorf("%s: want error code -32602, have %d", tt.name, code)
		}
	}
}

func TestBlockOverridesBlobBaseFee(t *testing.T) {
	var (
		cancun, prague = uint64(1000), uint64(2000)
		config         = *params.AllDevChainProtocolChanges
		excess         = uint64(0x2000000)
	)
	config.CancunTime, config.PragueTime = &cancun, &prague
	config.OsakaTime, config.BogotaTime = nil, nil

	timeOverride := func(time uint64) *hexutil.Uint64 {
		t := hexutil.Uint64(time)
		return &t
	}
	feeOverride := func(fee int64) *hexutil.Big {
		return (*hexutil.Big)(big.NewInt(fee))
	}
	tests := []struct {
		name      string
		header    *types.Header
		baseFee   *big.Int
		baseTime  uint64
		overrides BlockOverrides

		want *big.Int
	}{
		{
			name:     "no time override",
			header:   &types.Header{Number: big.NewInt(1), Time: 1500, ExcessBlobGas: &excess},
			baseTime: 1500,
			baseFee:  big.NewInt(23174),
			want:     big.NewInt(23174),
		},
		{
			name:      "same fork",
			header:    &types.Header{Number: big.NewInt(1), Time: 1500, ExcessBlobGas: &excess},
			baseTime:  1500,
			baseFee:   big.NewInt(23174),
			overrides: BlockOverrides{Time: timeOverride(1500)},
			want:      big.NewInt(23174),
		},
		{
			name:      "later fork",
			header:    &types.Header{Number: big.NewInt(1), Time: 1500, ExcessBlobGas: &excess},
			baseTime:  1500,
			baseFee:   big.NewInt(23174),
			overrides: BlockOverrides{Time: timeOverride(2500)},
			want:      big.NewInt(812),
		},
		{
			name:      "before cancun",
			header:    &types.Header{Number: big.NewInt(1), Time: 1500, ExcessBlobGas: &excess},
			baseTime:  1500,
			baseFee:   big.NewInt(23174),
			overrides: BlockOverrides{Time: timeOverride(500)},
			want:      nil,
		},
		{
			name:      "cancun from pre-cancun header",
			header:    &types.Header{Number: big.NewInt(1), Time: 0},
			baseTime:  0,
			baseFee:   nil,
			overrides: BlockOverrides{Time: timeOverride(1500)},
			want:      big.NewInt(1),
		},
		{
			name:      "explicit fee override wins",
			header:    &types.Header{Number: big.NewInt(1), Time: 1500, ExcessBlobGas: &excess},
			baseTime:  1500,
			baseFee:   big.NewInt(23174),
			overrides: BlockOverrides{Time: timeOverride(2500), BlobBaseFee: feeOverride(42)},
			want:      big.NewInt(42),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := vm.BlockContext{
				BlockNumber: big.NewInt(1),
				Time:        tt.baseTime,
				BlobBaseFee: tt.baseFee,
			}
			if err := tt.overrides.Apply(&ctx, tt.header, &config); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if tt.want == nil {
				if ctx.BlobBaseFee != nil {
					t.Fatalf("blob base fee: have %v, want nil", ctx.BlobBaseFee)
				}
				return
			}
			if ctx.BlobBaseFee == nil || ctx.BlobBaseFee.Cmp(tt.want) != 0 {
				t.Fatalf("blob base fee: have %v, want %v", ctx.BlobBaseFee, tt.want)
			}
		})
	}
}

func hex2Bytes(str string) *hexutil.Bytes {
	rpcBytes := hexutil.Bytes(common.FromHex(str))
	return &rpcBytes
}

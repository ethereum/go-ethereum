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

package native

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

type dummyErc7562OpCtx struct {
	stack []uint256.Int
}

func (d *dummyErc7562OpCtx) MemoryData() []byte         { return nil }
func (d *dummyErc7562OpCtx) StackData() []uint256.Int   { return d.stack }
func (d *dummyErc7562OpCtx) Caller() common.Address     { return common.Address{} }
func (d *dummyErc7562OpCtx) Address() common.Address    { return common.Address{} }
func (d *dummyErc7562OpCtx) CallValue() *uint256.Int    { return uint256.NewInt(0) }
func (d *dummyErc7562OpCtx) CallInput() []byte          { return nil }
func (d *dummyErc7562OpCtx) ContractCode() []byte       { return nil }
func (d *dummyErc7562OpCtx) RefundBeforeOpcode() uint64 { return 0 }

func TestErc7562NegativeStackTopItemsSize(t *testing.T) {
	tr, err := newErc7562TracerObject(json.RawMessage(`{"stackTopItemsSize": -1}`))
	if err == nil {
		// Unpatched path: exercise OnOpcode to surface the makeslice panic cleanly if err == nil.
		tr.OnTxStart(&tracing.VMContext{}, types.NewTx(&types.LegacyTx{}), common.Address{})
		tr.OnEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, tracing.Gas{}, big.NewInt(0))
		tr.OnOpcode(0, byte(vm.STOP), tracing.Gas{}, tracing.OpCost{}, &dummyErc7562OpCtx{stack: make([]uint256.Int, 1)}, nil, 0, nil)
		t.Fatal("expected error for negative stackTopItemsSize")
	}

	// Verify getFullConfiguration clamps non-positive values and preserves explicit positive values.
	require.Equal(t, 3, getFullConfiguration(erc7562TracerConfig{StackTopItemsSize: 0}).StackTopItemsSize)
	require.Equal(t, 3, getFullConfiguration(erc7562TracerConfig{StackTopItemsSize: -5}).StackTopItemsSize)
	require.Equal(t, 5, getFullConfiguration(erc7562TracerConfig{StackTopItemsSize: 5}).StackTopItemsSize)

	clamped := &erc7562Tracer{
		callstackWithOpcodes: make([]callFrameWithOpcodes, 0, 1),
		config:               getFullConfiguration(erc7562TracerConfig{StackTopItemsSize: -1}),
		keccakPreimages:      make(map[string]struct{}),
		ignoredOpcodes:       make(map[vm.OpCode]struct{}),
	}
	clamped.OnTxStart(&tracing.VMContext{}, types.NewTx(&types.LegacyTx{}), common.Address{})
	clamped.OnEnter(0, byte(vm.CALL), common.Address{}, common.Address{}, nil, tracing.Gas{}, big.NewInt(0))
	clamped.OnOpcode(0, byte(vm.STOP), tracing.Gas{}, tracing.OpCost{}, &dummyErc7562OpCtx{stack: make([]uint256.Int, 1)}, nil, 0, nil)
}

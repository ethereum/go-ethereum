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

package simulated

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

func TestBackendSimulateV1(t *testing.T) {
	from := common.HexToAddress("0x1000")
	contract := common.HexToAddress("0x2000")
	// Increment storage slot zero and return its new value.
	code := common.FromHex("0x5f54600101805f555f5260205ff3")
	backend := NewBackend(types.GenesisAlloc{
		from:     {Balance: big.NewInt(1e18)},
		contract: {Code: code, Balance: new(big.Int)},
	})
	defer backend.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := backend.Client()
	head, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := rpc.BlockNumberOrHashWithHash(head.Hash(), true)
	call := ethereum.CallMsg{
		From:      from,
		To:        &contract,
		Gas:       500000,
		GasFeeCap: new(big.Int).Mul(head.BaseFee, big.NewInt(2)),
	}
	opts := ethclient.SimulateOptions{
		BlockStateCalls: []ethclient.SimulateBlock{{Calls: []ethereum.CallMsg{call, call}}},
		Validation:      true,
	}
	// Each run starts from the same state, but its second call observes the
	// first call's write. Neither run modifies the real simulated chain.
	for run := 0; run < 2; run++ {
		blocks, err := backend.SimulateV1(ctx, opts, &base)
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if len(blocks) != 1 || len(blocks[0].Calls) != 2 {
			t.Fatalf("run %d: unexpected results: %+v", run, blocks)
		}
		for i, result := range blocks[0].Calls {
			if result.Status != types.ReceiptStatusSuccessful || result.Error != nil {
				t.Fatalf("run %d call %d: unsuccessful result: %+v", run, i, result)
			}
			if got := new(big.Int).SetBytes(result.ReturnValue); got.Cmp(big.NewInt(int64(i+1))) != 0 {
				t.Fatalf("run %d call %d: got %v, want %d", run, i, got, i+1)
			}
		}
	}
	storage, err := client.StorageAt(ctx, contract, common.Hash{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if new(big.Int).SetBytes(storage).Sign() != 0 {
		t.Fatalf("simulation changed canonical storage: %x", storage)
	}
	after, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if after.Hash() != head.Hash() {
		t.Fatalf("simulation changed canonical head: %s -> %s", head.Hash(), after.Hash())
	}
	if _, err := backend.SimulateV1(ctx, ethclient.SimulateOptions{}, &base); err == nil {
		t.Fatal("expected empty simulation input to fail")
	}
}

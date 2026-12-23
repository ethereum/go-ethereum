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

package core

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func TestEIP8483PredeployConstants(t *testing.T) {
	if got := len(params.ValidatorPQRegistrationCode); got != 570 {
		t.Fatalf("validator runtime bytecode length = %d, want 570", got)
	}
	if got := len(params.BuilderPQRegistrationCode); got != 504 {
		t.Fatalf("builder runtime bytecode length = %d, want 504", got)
	}
	if got := len(params.LeanXMSSVerifierCode); got != 908 {
		t.Fatalf("leanXMSS verifier runtime bytecode length = %d, want 908", got)
	}
	wantVerifierHash := common.HexToHash("0x34334d08c800f1af261fec61ad580792487f1113de46147bb9c4587a167972ac")
	if got := crypto.Keccak256Hash(params.LeanXMSSVerifierCode); got != wantVerifierHash {
		t.Fatalf("leanXMSS verifier codehash = %s, want %s", got, wantVerifierHash)
	}

	// Verify EIP-7997 CREATE2 address derivation for all three contracts.
	makeSalt := func(v uint64) [32]byte {
		var s [32]byte
		binary.BigEndian.PutUint64(s[24:], v)
		return s
	}
	validatorInit := append(common.FromHex("0x61023a80600a5f395ff3"), params.ValidatorPQRegistrationCode...)
	builderInit := append(common.FromHex("0x6101f880600a5f395ff3"), params.BuilderPQRegistrationCode...)
	verifierInit := append(common.FromHex("0x34600e5761038c8060125f395ff35b5f5ffd"), params.LeanXMSSVerifierCode...)

	cases := []struct {
		name     string
		initCode []byte
		salt     uint64
		want     common.Address
	}{
		{"validator", validatorInit, 20016546, params.ValidatorPQRegistrationAddress},
		{"builder", builderInit, 11116990, params.BuilderPQRegistrationAddress},
		{"verifier", verifierInit, 5845599, params.LeanXMSSVerifierAddress},
	}
	for _, tc := range cases {
		got := crypto.CreateAddress2(params.DeterministicFactoryAddress, makeSalt(tc.salt), crypto.Keccak256(tc.initCode))
		if got != tc.want {
			t.Errorf("%s CREATE2 address = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestEIP8483ContractExecution(t *testing.T) {
	cfg := *params.MergedTestChainConfig
	zero := uint64(0)
	cfg.AmsterdamTime = &zero
	cfg.BogotaTime = &zero

	sender := common.HexToAddress("0x1111111111111111111111111111111111111111")
	alloc := SystemContractAllocs()
	alloc[sender] = types.Account{Balance: new(big.Int).Mul(big.NewInt(10), big.NewInt(params.Ether))}

	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	for addr, acc := range alloc {
		statedb.SetBalance(addr, uint256.MustFromBig(acc.Balance), 0)
		statedb.SetNonce(addr, acc.Nonce, 0)
		if len(acc.Code) > 0 {
			statedb.SetCode(addr, acc.Code, 0)
		}
	}

	blockCtx := vm.BlockContext{
		CanTransfer: CanTransfer,
		Transfer:    Transfer,
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
		Coinbase:    common.Address{},
		BlockNumber: big.NewInt(1),
		Time:        12,
		Difficulty:  big.NewInt(0),
		Random:      &common.Hash{},
		GasLimit:    30_000_000,
		BaseFee:     big.NewInt(1),
	}
	evm := vm.NewEVM(blockCtx, statedb, &cfg, vm.Config{})

	const wantFee = 500_000_000_000_000 // 0.0005 ETH

	gas1M := vm.NewGasBudget(1_000_000, 1_000_000)
	gas30M := vm.NewGasBudget(30_000_000, 30_000_000)

	// 1. Validator fee getter returns 0.0005 ETH.
	ret, _, err := evm.Call(sender, params.ValidatorPQRegistrationAddress, nil, gas1M, uint256.NewInt(0))
	if err != nil {
		t.Fatalf("validator fee getter failed: %v", err)
	}
	if len(ret) != 32 || new(uint256.Int).SetBytes(ret).Uint64() != wantFee {
		t.Fatalf("validator fee = %x, want %d", ret, wantFee)
	}

	// 2. Builder fee getter returns 0.0005 ETH.
	ret, _, err = evm.Call(sender, params.BuilderPQRegistrationAddress, nil, gas1M, uint256.NewInt(0))
	if err != nil {
		t.Fatalf("builder fee getter failed: %v", err)
	}
	if len(ret) != 32 || new(uint256.Int).SetBytes(ret).Uint64() != wantFee {
		t.Fatalf("builder fee = %x, want %d", ret, wantFee)
	}

	// 3. 128-byte consolidation queues and dequeues a 150-byte record with sweep_threshold == 0.
	validatorPubkey := bytes.Repeat([]byte{0xaa}, 48)
	targetPubkey := bytes.Repeat([]byte{0xbb}, 48)
	consolidationInput := make([]byte, 128)
	copy(consolidationInput[0:48], validatorPubkey)
	// bytes 48:80 are 32 zero bytes (consolidation prefix)
	copy(consolidationInput[80:128], targetPubkey)

	ret, _, err = evm.Call(sender, params.ValidatorPQRegistrationAddress, consolidationInput, gas1M, uint256.NewInt(wantFee))
	if err != nil {
		t.Fatalf("consolidation call failed: %v", err)
	}
	if len(ret) != 0 {
		t.Fatalf("consolidation returned %d bytes, want 0", len(ret))
	}

	// Dequeue via system call with empty calldata.
	dequeued, _, err := evm.Call(params.SystemAddress, params.ValidatorPQRegistrationAddress, nil, gas30M, uint256.NewInt(0))
	if err != nil {
		t.Fatalf("system dequeue failed: %v", err)
	}
	if len(dequeued) != 150 {
		t.Fatalf("dequeued length = %d, want 150", len(dequeued))
	}
	if !bytes.Equal(dequeued[0:20], sender.Bytes()) {
		t.Errorf("source_address = %x, want %x", dequeued[0:20], sender.Bytes())
	}
	if !bytes.Equal(dequeued[20:68], validatorPubkey) {
		t.Errorf("validator_pubkey mismatch")
	}
	if !bytes.Equal(dequeued[68:100], make([]byte, 32)) {
		t.Errorf("consolidation prefix not zero: %x", dequeued[68:100])
	}
	if !bytes.Equal(dequeued[100:148], targetPubkey) {
		t.Errorf("target_pubkey mismatch")
	}
	if dequeued[148] != 0 || dequeued[149] != 0 {
		t.Errorf("sweep_threshold = %x, want 0000", dequeued[148:150])
	}

	// 4. System call with non-empty calldata sets inhibitor.
	if _, _, err := evm.Call(params.SystemAddress, params.ValidatorPQRegistrationAddress, []byte{0x01}, gas30M, uint256.NewInt(0)); err != nil {
		t.Fatalf("system call with calldata failed: %v", err)
	}
	if _, _, err := evm.Call(sender, params.ValidatorPQRegistrationAddress, nil, gas1M, uint256.NewInt(0)); err == nil {
		t.Fatalf("validator fee getter should revert when inhibitor is active")
	}
	if _, _, err := evm.Call(sender, params.ValidatorPQRegistrationAddress, consolidationInput, gas1M, uint256.NewInt(wantFee)); err == nil {
		t.Fatalf("consolidation should revert when inhibitor is active")
	}
}

func TestEIP8483BALItemLimit(t *testing.T) {
	makeBALWithItems := func(n uint64) *bal.BlockAccessList {
		reads := make([]*uint256.Int, n-1)
		for i := range reads {
			reads[i] = uint256.NewInt(uint64(i))
		}
		list := bal.BlockAccessList{{
			Address:      common.HexToAddress("0x01"),
			StorageReads: reads,
		}}
		return &list
	}

	const gasLimit = uint64(10) * params.BALItemCost // base limit = 10 items
	engine := beacon.New(ethash.NewFaker())

	check := func(t *testing.T, isBogota bool, items uint64, wantErr bool) {
		t.Helper()
		cfg := *params.MergedTestChainConfig
		zero := uint64(0)
		cfg.AmsterdamTime = &zero
		if isBogota {
			cfg.BogotaTime = &zero
		}
		gspec := &Genesis{Config: &cfg, Alloc: SystemContractAllocs()}
		bc, err := NewBlockChain(rawdb.NewMemoryDatabase(), gspec, engine, nil)
		if err != nil {
			t.Fatalf("new blockchain: %v", err)
		}
		defer bc.Stop()

		list := makeBALWithItems(items)
		balHash := list.Hash()
		header := &types.Header{
			ParentHash:          bc.Genesis().Hash(),
			UncleHash:           types.EmptyUncleHash,
			TxHash:              types.EmptyTxsHash,
			WithdrawalsHash:     &types.EmptyWithdrawalsHash,
			Number:              big.NewInt(1),
			GasLimit:            gasLimit,
			Time:                12,
			BlockAccessListHash: &balHash,
		}
		block := types.NewBlockWithHeader(header).WithBody(types.Body{Withdrawals: []*types.Withdrawal{}}).WithAccessList(list)
		err = bc.Validator().ValidateBody(block)
		if (err != nil) != wantErr {
			t.Errorf("isBogota=%v items=%d: got err=%v, wantErr=%v", isBogota, items, err, wantErr)
		}
	}

	// Bogota: gasLimit/ITEM_COST + 12000 allowed, + 12001 rejected.
	check(t, true, 10+params.BALSystemItems, false)
	check(t, true, 10+params.BALSystemItems+1, true)

	// Amsterdam: gasLimit/ITEM_COST allowed, + 1 rejected.
	check(t, false, 10, false)
	check(t, false, 11, true)
}

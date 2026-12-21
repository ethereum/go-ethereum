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
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/leansphincs"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// TestHegotaDevnet1DefaultAccountNativeVouch exercises a keyed default-code
// account (0xef0101 || DEFAULT_ACCOUNT) using VOUCH_SELECTOR (0x02) to vouch
// for an ecRecover signature across frames, clearing the vouch with zero, and
// undoing a vouch on atomic-batch rollback.
func TestHegotaDevnet1DefaultAccountNativeVouch(t *testing.T) {
	// Prepare an ECDSA signature from senderKey over a message hash.
	msgHash := crypto.Keccak256Hash([]byte("permit-vouch-integration"))
	sig, err := crypto.Sign(msgHash[:], senderKey)
	if err != nil {
		t.Fatal(err)
	}
	var ecInput [128]byte
	copy(ecInput[0:32], msgHash[:])
	ecInput[63] = sig[64] + 27
	copy(ecInput[64:96], sig[0:32])
	copy(ecInput[96:128], sig[32:64])
	vouchKey := crypto.Keccak256Hash(ecInput[:])

	// Consumer calls ecRecover(calldata) and stores returndatasize at slot 0 and
	// the returned word at slot 1.
	consumer := common.HexToAddress("0xbeef01")
	reverter := common.HexToAddress("0xbeef02")
	consumerCode := program.New().
		Op(vm.CALLDATASIZE).Push(0).Push(0).Op(vm.CALLDATACOPY).
		Push(32).Push(128).Op(vm.CALLDATASIZE).Push(0).Push(1).Op(vm.GAS).Op(vm.STATICCALL).Op(vm.POP).
		Op(vm.RETURNDATASIZE).Push(0).Op(vm.SSTORE).
		Push(128).Op(vm.MLOAD).Push(1).Op(vm.SSTORE).
		Bytes()
	reverterCode := program.New().Push(0).Push(0).Op(vm.REVERT).Bytes()

	// Keyed account uses SECP256K1_VERIFIER stored in KEY_SLOT..KEY_SLOT+1.
	var keyWords [2 * common.HashLength]byte
	copy(keyWords[:20], params.Secp256k1VerifierAddress[:])
	keyWords[20] = 32
	copy(keyWords[21+12:21+32], senderAddr[:])

	keySlot0 := params.DefaultAccountKeySlot
	keySlot1 := new(uint256.Int).AddUint64(new(uint256.Int).SetBytes(keySlot0[:]), 1).Bytes32()

	baseAlloc := types.GenesisAlloc{
		senderAddr: {
			Balance: new(big.Int).Mul(big.NewInt(10), big.NewInt(params.Ether)),
			Code:    types.AddressToEIP7851Delegation(params.DefaultAccountAddress),
			Storage: map[common.Hash]common.Hash{
				keySlot0: common.Hash(keyWords[0:32]),
				keySlot1: common.Hash(keyWords[32:64]),
			},
		},
		consumer: {Code: consumerCode},
		reverter: {Code: reverterCode},
	}

	vouchData := func(val common.Hash) []byte {
		return slices.Concat([]byte{params.FrameTxVouchSelector}, vouchKey[:], val[:])
	}
	limits := types.Limits{Execution: 200_000, State: 500_000}
	slot0 := common.Hash{}
	slot1 := common.BigToHash(big.NewInt(1))

	t.Run("vouch then clear across frames", func(t *testing.T) {
		sdb := mkState(baseAlloc)
		evm := frameTestEVM(sdb, 5, 0)
		// Frame 0: PROOF (prepended by frameTestTx)
		// Frame 1: VERIFY (default code checks KEY_SLOT)
		// Frame 2: SENDER default-code VOUCH(key, 1)
		// Frame 3: DEFAULT consumer calls ecRecover -> must return senderAddr
		// Frame 4: SENDER default-code VOUCH(key, 0) (clear)
		// Frame 5: DEFAULT consumer calls ecRecover -> must return empty
		frames := []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int), Data: vouchData(common.BigToHash(big.NewInt(1)))},
			{Mode: types.ModeDefault, Target: &consumer, GasLimits: limits, Value: new(uint256.Int), Data: ecInput[:]},
		}
		res, err := ApplyMessage(evm, frameTestMessage(t, evm, frameTestTx(t, frames, 10, 2)), nil)
		if err != nil {
			t.Fatal(err)
		}
		for i, fr := range res.FrameReceipts {
			if fr.Status != frameStatusSuccess {
				t.Fatalf("frame %d status = %d, want success", i, fr.Status)
			}
		}
		if got := sdb.GetState(consumer, slot0); got != common.BigToHash(big.NewInt(32)) {
			t.Fatalf("ecRecover returndatasize = %x, want 32", got)
		}
		if got := common.BytesToAddress(sdb.GetState(consumer, slot1).Bytes()); got != senderAddr {
			t.Fatalf("ecRecover address = %x, want %x", got, senderAddr)
		}

		// Now test clearing inside a single tx: vouch -> clear -> ecRecover empty.
		sdb2 := mkState(baseAlloc)
		evm2 := frameTestEVM(sdb2, 5, 0)
		frames2 := []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int), Data: vouchData(common.BigToHash(big.NewInt(1)))},
			{Mode: types.ModeSender, GasLimits: limits, Value: new(uint256.Int), Data: vouchData(common.Hash{})},
			{Mode: types.ModeDefault, Target: &consumer, GasLimits: limits, Value: new(uint256.Int), Data: ecInput[:]},
		}
		res2, err := ApplyMessage(evm2, frameTestMessage(t, evm2, frameTestTx(t, frames2, 10, 2)), nil)
		if err != nil {
			t.Fatal(err)
		}
		for i, fr := range res2.FrameReceipts {
			if fr.Status != frameStatusSuccess {
				t.Fatalf("clear tx frame %d status = %d, want success", i, fr.Status)
			}
		}
		if got := sdb2.GetState(consumer, slot0); got != (common.Hash{}) {
			t.Fatalf("ecRecover succeeded after native clear: returndatasize=%x", got)
		}
	})

	t.Run("atomic batch rollback undoes native vouch", func(t *testing.T) {
		sdb := mkState(baseAlloc)
		evm := frameTestEVM(sdb, 5, 0)
		frames := []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: limits, Value: new(uint256.Int), Data: vouchData(common.BigToHash(big.NewInt(1)))},
			{Mode: types.ModeDefault, Target: &reverter, GasLimits: limits, Value: new(uint256.Int)},
			{Mode: types.ModeDefault, Target: &consumer, GasLimits: limits, Value: new(uint256.Int), Data: ecInput[:]},
		}
		res, err := ApplyMessage(evm, frameTestMessage(t, evm, frameTestTx(t, frames, 10, 2)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.FrameReceipts[3].Status != frameStatusFailed {
			t.Fatalf("reverter status = %d, want failed", res.FrameReceipts[3].Status)
		}
		if res.FrameReceipts[4].Status != frameStatusSuccess {
			t.Fatalf("consumer status = %d, want success", res.FrameReceipts[4].Status)
		}
		if got := sdb.GetState(consumer, slot0); got != (common.Hash{}) {
			t.Fatalf("ecRecover succeeded after atomic-batch rollback: returndatasize=%x", got)
		}
	})
}

// TestHegotaDevnet1CounterfactualPQAccount exercises an ECDSA-free account born
// via EIP-7997 CREATE2 + EIP-7851 SETSELFDELEGATE(DEFAULT_ACCOUNT) in initcode
// with a 160-bit leanSPHINCS key, authenticated in its very first frame tx:
// [PROOF(leanSPHINCS), DEFAULT(7997 deploy), VERIFY(sender), SENDER(transfer)].
func TestHegotaDevnet1CounterfactualPQAccount(t *testing.T) {
	// Derive a deterministic 160-bit leanSPHINCS key (Standard profile).
	var seed [leansphincs.SeedSize]byte
	seed[31] = 0x42
	sk, err := leansphincs.GenerateKey(seed[:], leansphincs.Standard)
	if err != nil {
		t.Fatal(err)
	}
	pk := sk.PublicKey() // 40 bytes

	// Pack verifier (20 B) || len(key)=40 (1 B) || key (40 B) = 61 bytes -> 2 words!
	var words [2 * common.HashLength]byte
	copy(words[0:20], params.LeanSphincsVerifierAddress[:])
	words[20] = byte(len(pk))
	copy(words[21:61], pk[:])

	slot0 := params.DefaultAccountKeySlot
	slot1 := new(uint256.Int).AddUint64(new(uint256.Int).SetBytes(slot0[:]), 1).Bytes32()

	// Initcode: SSTORE(slot0, w0), SSTORE(slot1, w1), SETSELFDELEGATE(DEFAULT_ACCOUNT).
	initcode := program.New().
		Push(words[0:32]).Push(slot0[:]).Op(vm.SSTORE).
		Push(words[32:64]).Push(slot1[:]).Op(vm.SSTORE).
		Push(params.DefaultAccountAddress[:]).Op(vm.SETSELFDELEGATE).
		Bytes()

	var salt common.Hash // bytes32(0)
	pqAddr := crypto.CreateAddress2(params.DeterministicFactoryAddress, salt, crypto.Keccak256(initcode))
	recipient := common.HexToAddress("0xcafe")

	alloc := SystemContractAllocs()
	alloc[pqAddr] = types.Account{Balance: new(big.Int).Mul(big.NewInt(10), big.NewInt(params.Ether))}

	factory := params.DeterministicFactoryAddress
	verifier := params.LeanSphincsVerifierAddress
	deployData := slices.Concat(salt[:], initcode)

	// Build claim: k=40 || m=40 || pk(40) || zero(40) + 6772-byte placeholder proof.
	claim := slices.Concat([]byte{40, 40}, pk[:], make([]byte, 40))
	placeholder := slices.Concat(claim, make([]byte, leansphincs.SignatureSize))

	ftx := &types.FrameTx{
		ChainID: uint256.NewInt(1),
		Nonce:   0,
		Sender:  pqAddr,
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &verifier, GasLimits: types.Limits{Execution: 30_000}, Value: new(uint256.Int), Data: placeholder},
			{Mode: types.ModeDefault, Target: &factory, GasLimits: types.Limits{Execution: 150_000, State: 600_000}, Value: new(uint256.Int), Data: deployData},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000, State: 250_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, Target: &recipient, GasLimits: types.Limits{Execution: 30_000, State: 250_000}, Value: uint256.NewInt(12345)},
		},
		Fees: types.Fees{MaxFee: uint256.NewInt(1e15), MaxPriorityFeePerGas: uint256.NewInt(2)},
	}
	tx := types.NewTx(ftx)
	sigHash40 := tx.FrameSigHash40()
	sig, err := sk.Sign(sigHash40[:])
	if err != nil {
		t.Fatal(err)
	}
	ftx.Frames[0].Data = slices.Concat(claim, sig[:])
	signedTx := types.NewTx(ftx)

	// Proof replacement must preserve canonical tx.Hash() while changing PayloadHash().
	if signedTx.Hash() != tx.Hash() {
		t.Fatalf("filling proof changed canonical tx hash: got %x want %x", signedTx.Hash(), tx.Hash())
	}
	if signedTx.PayloadHash() == tx.PayloadHash() {
		t.Fatal("filling proof did not change PayloadHash")
	}

	sdb := mkState(alloc)
	evm := frameTestEVM(sdb, 5, 0)
	res, err := ApplyMessage(evm, frameTestMessage(t, evm, signedTx), nil)
	if err != nil {
		t.Fatalf("counterfactual PQ first tx failed: %v", err)
	}
	for i, fr := range res.FrameReceipts {
		if fr.Status != frameStatusSuccess {
			t.Fatalf("frame %d status = %d, want success", i, fr.Status)
		}
	}
	wantCode := types.AddressToEIP7851Delegation(params.DefaultAccountAddress)
	if got := sdb.GetCode(pqAddr); !bytes.Equal(got, wantCode) {
		t.Fatalf("deployed PQ account code = %x, want %x", got, wantCode)
	}
	// EIP-161 CREATE2 sets nonce to 1, then payment APPROVE increments it to 2.
	if got := sdb.GetNonce(pqAddr); got != 2 {
		t.Fatalf("deployed PQ account nonce = %d, want 2", got)
	}
	if got := sdb.GetBalance(recipient); got.Uint64() != 12345 {
		t.Fatalf("recipient balance = %v, want 12345", got)
	}
}

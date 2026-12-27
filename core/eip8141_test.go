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
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/crypto/leansphincs"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// TestFrameDefaultSetKey exercises the two/three-slot boundary of an account
// key, including a transaction that installs a key, authenticates with it in
// the next frame, and then shortens it.
func TestFrameDefaultSetKey(t *testing.T) {
	verifier := common.HexToAddress("0xc0ffee")
	proof := func(k int, b byte) types.Frame {
		data := append([]byte{byte(k), 40}, bytes.Repeat([]byte{b}, k)...)
		return types.Frame{Mode: types.ModeProof, Target: &verifier, Value: new(uint256.Int),
			GasLimits: types.Limits{Execution: params.ColdAccountAccessAmsterdam}, Data: append(data, make([]byte, 40)...)}
	}
	setKey := func(k int, b byte) types.Frame {
		data := append([]byte{params.FrameTxSetKeySelector}, verifier[:]...)
		return types.Frame{Mode: types.ModeSender, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 100_000, State: 400_000},
			Data: append(data, bytes.Repeat([]byte{b}, k)...)}
	}
	for _, rollback := range []bool{false, true} {
		install, rotate := setKey(44, 0xaa), setKey(43, 0xbb)
		if rollback {
			install.Flags = types.AtomicBatchFlag
			rotate.Data[21] ^= 1 // New key was not proved.
		}
		frames := []types.Frame{proof(44, 0xaa), proof(43, 0xbb), frameTestVerify(), install, rotate}
		sdb := mkState(senderAlloc(types.GenesisAlloc{verifier: {Code: []byte{byte(vm.STOP)}}}))
		evm := frameTestEVM(sdb, 0, 0)
		tx := frameTestTx(t, frames, 1, 0)
		result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
		if err != nil {
			t.Fatal(err)
		}
		a, b := result.FrameReceipts[4], result.FrameReceipts[5]
		if a.Status != frameStatusSuccess {
			t.Fatalf("set-key install failed: %+v", a)
		}
		if rollback {
			if b.Status != frameStatusFailed || a.StateGasUsed != 0 || len(sdb.GetCode(senderAddr)) != 0 || sdb.GetState(senderAddr, defaultKeySlot(0)) != (common.Hash{}) {
				t.Fatalf("failed key rotation did not unroll installation: %+v %+v", a, b)
			}
			continue
		}
		if b.Status != frameStatusSuccess || a.StateGasUsed != (params.AuthorizationCreationSize+3*params.StorageCreationSize)*params.CostPerStateByte || b.StateGasUsed != 0 || !bytes.Equal(sdb.GetCode(senderAddr), types.AddressToEIP7851Delegation(params.DefaultAccountAddress)) {
			t.Fatalf("key rotation receipts: %+v %+v, code %x", a, b, sdb.GetCode(senderAddr))
		}
		// The 44th byte of the old key occupied the third slot. A 43-byte
		// replacement must leave that slot untouched, including its state charge.
		encoded := append(bytes.Clone(verifier[:]), byte(43))
		encoded = append(encoded, bytes.Repeat([]byte{0xbb}, 43)...)
		for i, want := range []common.Hash{common.Hash(encoded[:32]), common.Hash(encoded[32:]), {0xaa}} {
			if got := sdb.GetState(senderAddr, defaultKeySlot(i)); got != want {
				t.Errorf("key word %d: %x, want %x", i, got, want)
			}
		}
		// Every slot was warm after installation. Reads include all three
		// old words; the two dirty updates have only their warm access cost.
		if want := params.WarmAccountAccessAmsterdam + 5*params.WarmStorageAccessAmsterdam; b.GasUsed != want {
			t.Errorf("rotate gas %d, want %d", b.GasUsed, want)
		}
	}
}

// TestFrameDefaultKeyIndicator checks that a stored key authenticates only an
// account with the ECDSA-disabled indicator. An EIP-7702 indicator follows its
// delegate and executes empty code.
func TestFrameDefaultKeyIndicator(t *testing.T) {
	key := common.BytesToHash(senderAddr[:])
	storage := accountKeyStorage(params.Secp256k1VerifierAddress, key[:])
	const verifyGas = params.WarmAccountAccessAmsterdam + 2*params.ColdStorageAccessAmsterdam
	for _, tc := range []struct {
		code []byte
		gas  uint64
		ok   bool
	}{
		{types.AddressToEIP7851Delegation(params.DefaultAccountAddress), verifyGas, true},
		{types.AddressToEIP7851Delegation(params.DefaultAccountAddress), verifyGas - 1, false},
		{types.AddressToEIP7702Delegation(params.DefaultAccountAddress), verifyGas, false},
	} {
		sdb := mkState(types.GenesisAlloc{senderAddr: {Code: tc.code, Storage: storage, Balance: big.NewInt(1e18)}})
		evm := frameTestEVM(sdb, 0, 0)
		verify := frameTestVerify()
		verify.GasLimits.Execution = tc.gas
		tx := frameTestTx(t, []types.Frame{verify}, 1, 0)
		result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
		if !tc.ok {
			if !errors.Is(err, ErrFrameTxInvalidExecution) {
				t.Fatalf("code %x, gas %d: %v", tc.code, tc.gas, err)
			}
		} else if err != nil || result.FrameReceipts[1].GasUsed != verifyGas {
			t.Fatalf("code %x, gas %d: %v, %v", tc.code, tc.gas, result, err)
		}
	}
}

// TestFrameDefaultLeanSphincsKey checks that an account keyed to a leanSPHINCS
// public key, which has no ECDSA key, can send a frame transaction.
func TestFrameDefaultLeanSphincsKey(t *testing.T) {
	key, err := leansphincs.GenerateKey(make([]byte, leansphincs.SeedSize), leansphincs.Standard)
	if err != nil {
		t.Fatal(err)
	}
	var (
		pk        = key.PublicKey()
		claim     = slices.Concat([]byte{byte(len(pk)), leansphincs.MessageSize}, pk, make([]byte, leansphincs.MessageSize))
		account   = common.HexToAddress("0x5ec5")
		recipient = common.HexToAddress("0xcafe")
	)
	ftx := &types.FrameTx{
		ChainID: uint256.MustFromBig(cfg8037.ChainID),
		Sender:  account,
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &params.LeanSphincsVerifierAddress, GasLimits: types.Limits{Execution: params.WarmAccountAccessAmsterdam + params.LeanSphincsVerifierGas}, Value: new(uint256.Int), Data: slices.Concat(claim, make([]byte, leansphincs.SignatureSize))},
			frameTestVerify(),
			{Mode: types.ModeSender, Target: &recipient, GasLimits: types.Limits{Execution: 30_000}, Value: uint256.NewInt(7)},
		},
		Fees: types.Fees{MaxFee: uint256.NewInt(1e15), MaxPriorityFeePerGas: uint256.NewInt(2)},
	}
	unsigned := types.NewTx(ftx)
	sigHash := unsigned.FrameSigHash40()
	sig, err := key.Sign(sigHash[:])
	if err != nil {
		t.Fatal(err)
	}
	copy(ftx.Frames[0].Data[len(claim):], sig)
	signed := types.NewTx(ftx)
	if signed.Hash() != unsigned.Hash() || signed.PayloadHash() == unsigned.PayloadHash() {
		t.Fatal("the proof must change the payload hash alone")
	}

	sdb := mkState(types.GenesisAlloc{
		account:   {Balance: big.NewInt(1e18), Code: types.AddressToEIP7851Delegation(params.DefaultAccountAddress), Storage: accountKeyStorage(params.LeanSphincsVerifierAddress, pk)},
		recipient: {Balance: big.NewInt(1)},
	})
	evm := frameTestEVM(sdb, 5, 0)
	if _, err := ApplyMessage(evm, frameTestMessage(t, evm, unsigned), nil); !errors.Is(err, ErrFrameTxInvalidExecution) {
		t.Fatalf("unsigned transaction: %v", err)
	}
	result, err := ApplyMessage(evm, frameTestMessage(t, evm, signed), nil)
	if err != nil {
		t.Fatal(err)
	}
	if types.FrameTxStatus(result.FrameReceipts) != types.ReceiptStatusSuccessful || sdb.GetNonce(account) != 1 || sdb.GetBalance(recipient).Uint64() != 8 {
		t.Fatalf("receipts %+v, nonce %d, recipient balance %v", result.FrameReceipts, sdb.GetNonce(account), sdb.GetBalance(recipient))
	}
}

// accountKeyStorage returns the storage of an account on the default code with
// the given key.
func accountKeyStorage(verifier common.Address, key []byte) map[common.Hash]common.Hash {
	var words [3 * common.HashLength]byte
	copy(words[:], verifier[:])
	words[common.AddressLength] = byte(len(key))
	copy(words[common.AddressLength+1:], key)
	storage := make(map[common.Hash]common.Hash)
	for i := 0; i*common.HashLength < common.AddressLength+1+len(key); i++ {
		storage[defaultKeySlot(i)] = common.Hash(words[i*common.HashLength:])
	}
	return storage
}

// TestFrameProofAccessList checks that a proof frame can't observe the accounts
// the transaction has warmed. Its verifier calls a precompile delegated to an
// account, whose cold access the frame has to pay for even if the account is
// the coinbase.
func TestFrameProofAccessList(t *testing.T) {
	identity := common.BytesToAddress([]byte{0x04})
	verifier := common.HexToAddress("0xbeef10")
	delegate := common.HexToAddress("0xbeef11")
	alloc := senderAlloc(types.GenesisAlloc{
		verifier: {Code: program.New().StaticCall(nil, identity, 0, 0, 0, 0).Op(vm.STOP).Bytes()},
		identity: {Code: types.AddressToEIP7702Delegation(delegate)},
		delegate: {Code: []byte{byte(vm.STOP)}},
	})
	const cold = params.ColdAccountAccessAmsterdam
	for _, coinbase := range []common.Address{common.HexToAddress("0x1111"), delegate} {
		// The verifier's own access, then the delegate's in the second case.
		for limit, want := range map[uint64]error{cold + 1000: ErrFrameTxInvalidExecution, 2*cold + 1000: nil} {
			tx := frameTestTx(t, []types.Frame{
				{Mode: types.ModeProof, Target: &verifier, GasLimits: types.Limits{Execution: limit}, Value: new(uint256.Int), Data: types.Secp256k1Claim(senderAddr, common.Hash{})},
				frameTestVerify(),
			}, 10, 2)
			evm := frameTestEVM(mkState(alloc), 5, 0)
			evm.Context.Coinbase = coinbase
			if _, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil); !errors.Is(err, want) {
				t.Errorf("coinbase %x, gas %d: %v, want %v", coinbase, limit, err, want)
			}
		}
	}
}

// TestFrameSystemAddressSender checks that a frame sent by the system address
// isn't taken for a system call, which neither moves value nor logs it.
func TestFrameSystemAddressSender(t *testing.T) {
	recipient := common.HexToAddress("0xbeef20")
	sdb := mkState(types.GenesisAlloc{
		// Approves any transaction.
		params.SystemAddress: {Balance: big.NewInt(1e18), Code: []byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}},
		recipient:            {Balance: big.NewInt(1), Code: []byte{byte(vm.STOP)}}, // Without code, the default code moves the value.
	})
	tx := types.NewTx(&types.FrameTx{
		ChainID: uint256.MustFromBig(cfg8037.ChainID),
		Sender:  params.SystemAddress,
		Frames: []types.Frame{
			frameTestVerify(),
			{Mode: types.ModeSender, Target: &recipient, GasLimits: types.Limits{Execution: 50_000}, Value: uint256.NewInt(7)},
		},
		Fees: types.Fees{MaxFee: uint256.NewInt(1e15), MaxPriorityFeePerGas: uint256.NewInt(1)},
	})
	sdb.SetTxContext(tx.Hash(), 0, 1)
	evm := frameTestEVM(sdb, 5, 0)
	result, err := ApplyMessage(evm, frameTestMessage(t, evm, tx), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := result.FrameReceipts[1]; r.Status != frameStatusSuccess || len(r.Logs) != 1 || sdb.GetBalance(recipient).Uint64() != 8 {
		t.Fatalf("receipt %+v, recipient balance %v", r, sdb.GetBalance(recipient))
	}
}

// TestFrameReceiptDerivation checks the derived fields of a frame transaction's
// receipt: it creates no contract, and the logs it shares with its frames have
// the metadata of the block.
func TestFrameReceiptDerivation(t *testing.T) {
	var (
		recipient = common.HexToAddress("0xbeef20")
		number    = big.NewInt(1)
		hash      = common.Hash{1}
		sdb       = mkState(senderAlloc(types.GenesisAlloc{recipient: {Balance: big.NewInt(1)}}))
		evm       = frameTestEVM(sdb, 5, 0)
	)
	tx := frameTestTx(t, []types.Frame{
		frameTestVerify(),
		{Mode: types.ModeSender, Target: &recipient, GasLimits: types.Limits{Execution: 50_000}, Value: uint256.NewInt(7)},
	}, 10, 2)
	sdb.SetTxContext(tx.Hash(), 0, 1)
	receipt, _, err := ApplyTransactionWithEVM(t.Context(), frameTestMessage(t, evm, tx), NewGasPool(10_000_000), sdb, number, hash, 100, tx, evm)
	if err != nil {
		t.Fatal(err)
	}
	deriveFullReceipt(receipt, evm, sdb, number, hash, 100, tx)
	if receipt.ContractAddress != (common.Address{}) {
		t.Errorf("contract address %x, want none", receipt.ContractAddress)
	}
	if logs := receipt.FrameReceipts[2].Logs; len(logs) != 1 || logs[0].TxHash != tx.Hash() || logs[0].BlockHash != hash {
		t.Errorf("frame logs %+v, want one with the block's metadata", logs)
	}
}

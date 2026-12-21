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

package vm

import (
	"bytes"
	"crypto/sha3"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/leansphincs"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// TestLeanSphincsVerifier checks the verifier against the EIP-8141 mixed
// signature vector, against signatures of the reference evm/sphincs.py of
// ethereum/lean-sphincs at commit 27c690a4 (the ref-* vectors: the zero seed's
// known answer, and the key of seed Keccak-256("leanSPHINCS key 1") signing
// SHAKE256("leanSPHINCS message 3", 40) at a counter or digit sum the signer
// does not use, or with a bit of its root flipped), against an automated key
// signing at the last top leaf, and against the package's own signer.
func TestLeanSphincsVerifier(t *testing.T) {
	if params.LeanSphincsPublicKeyLength != leansphincs.PublicKeySize || params.LeanSphincsSignatureLength != leansphincs.SignatureSize {
		t.Fatalf("params sizes %d/%d, crypto/leansphincs sizes %d/%d", params.LeanSphincsPublicKeyLength, params.LeanSphincsSignatureLength, leansphincs.PublicKeySize, leansphincs.SignatureSize)
	}
	v := protocolVerifiersBogota[params.LeanSphincsVerifierAddress]
	valid, err := loadJson("leanSphincsVerify")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range valid {
		if !v.Verify(common.Hex2Bytes(test.Input)) {
			t.Errorf("%s: valid proof rejected", test.Name)
		}
		if v.Gas != test.Gas {
			t.Errorf("%s: gas %d, want %d", test.Name, v.Gas, test.Gas)
		}
	}
	invalid, err := loadJsonFail("leanSphincsVerify")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range invalid {
		if v.Verify(common.Hex2Bytes(test.Input)) {
			t.Errorf("%s: invalid proof accepted", test.Name)
		}
	}

	// The verifier passes the 40-byte msg to the signature scheme unchanged.
	key, err := leansphincs.GenerateKey(crypto.Keccak256([]byte("leanSPHINCS")), leansphincs.Standard)
	if err != nil {
		t.Fatal(err)
	}
	pk := key.PublicKey()
	msgs := [][]byte{sha3.SumSHAKE256([]byte("msg 0"), leansphincs.MessageSize), sha3.SumSHAKE256([]byte("msg 1"), leansphincs.MessageSize)}
	sig, err := key.Sign(msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	for i, msg := range msgs {
		if got, want := v.Verify(bytes.Join([][]byte{{40, 40}, pk, msg, sig}, nil)), i == 0; got != want {
			t.Errorf("signature of msg 0 on msg %d: got %v, want %v", i, got, want)
		}
	}
}

func TestSecp256k1Verifier(t *testing.T) {
	key, _ := crypto.GenerateKey()
	msg := crypto.Keccak256([]byte("msg"))
	sig, _ := crypto.Sign(msg, key) // r || s || v, with low s
	signer := common.LeftPadBytes(crypto.PubkeyToAddress(key.PublicKey).Bytes(), 32)
	input := func(key []byte, v byte, rs []byte) []byte {
		return bytes.Join([][]byte{{32, 32}, key, msg, {v}, rs}, nil)
	}
	highS := new(big.Int).Sub(crypto.S256().Params().N, new(big.Int).SetBytes(sig[32:64]))
	verify := protocolVerifiersBogota[params.Secp256k1VerifierAddress].Verify
	for _, test := range []struct {
		name  string
		input []byte
		want  bool
	}{
		{"valid", input(signer, sig[64], sig[:64]), true},
		{"high s", input(signer, sig[64]^1, append(bytes.Clone(sig[:32]), common.LeftPadBytes(highS.Bytes(), 32)...)), false},
		{"recovery id 27", input(signer, sig[64]+27, sig[:64]), false},
		{"no curve point at r", input(signer, 0, []byte{31: 5, 63: 1}), false},
		{"other signer", input(make([]byte, 32), sig[64], sig[:64]), false},
		{"one byte long", append(input(signer, sig[64], sig[:64]), 0), false},
		{"key length 36", append([]byte{36, 32}, input(signer, sig[64], sig[:64])[2:]...), false},
	} {
		if got := verify(test.input); got != test.want {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
}

// TestProtocolVerifierCalls checks that every message call to a protocol
// verifier halts, whatever code the address holds, and that a delegation to one
// resolves to empty code.
func TestProtocolVerifierCalls(t *testing.T) {
	valid, err := loadJson("leanSphincsVerify")
	if err != nil {
		t.Fatal(err)
	}
	// The input never reaches a verifier: a call halts whatever it is given.
	input := common.Hex2Bytes(valid[0].Input)
	for verifier := range protocolVerifiersBogota {
		testProtocolVerifierCalls(t, verifier, input)
	}
}

func testProtocolVerifierCalls(t *testing.T, verifier common.Address, input []byte) {
	var (
		caller    = common.Address{0xca}
		authority = common.Address{0xde}
		gas       = NewGasBudget(100_000, 0)
		one       = uint256.NewInt(1)
		// Returns the word 1, so a call that ran it would succeed.
		code = []byte{byte(PUSH1), 1, byte(PUSH0), byte(MSTORE), byte(PUSH1), 32, byte(PUSH0), byte(RETURN)}
	)
	newEVM := func(bogota bool) *EVM {
		db, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		db.SetCode(verifier, code, tracing.CodeChangeUnspecified)
		db.SetCode(authority, types.AddressToEIP7702Delegation(verifier), tracing.CodeChangeUnspecified)
		db.SetBalance(caller, uint256.NewInt(10), tracing.BalanceChangeUnspecified)
		cfg := amsterdam8037Config()
		if bogota {
			cfg.BogotaTime = new(uint64)
		}
		return NewEVM(amsterdam8037EVM(db).Context, db, cfg, Config{})
	}
	evm := newEVM(true)
	calls := map[string]func(common.Address) ([]byte, GasBudget, error){
		"CALL": func(to common.Address) ([]byte, GasBudget, error) {
			return evm.Call(caller, to, input, gas, one)
		},
		"CALLCODE": func(to common.Address) ([]byte, GasBudget, error) {
			return evm.CallCode(caller, to, input, gas, one)
		},
		"DELEGATECALL": func(to common.Address) ([]byte, GasBudget, error) {
			return evm.DelegateCall(caller, caller, to, input, gas, new(uint256.Int))
		},
		"STATICCALL": func(to common.Address) ([]byte, GasBudget, error) {
			return evm.StaticCall(caller, to, input, gas)
		},
	}
	for name, call := range calls {
		ret, left, err := call(verifier)
		if !errors.Is(err, errCallToProtocolVerifier) || ret != nil || left.ExecutionGas != 0 {
			t.Errorf("%s verifier: ret %x, gas left %d, err %v; want a halt consuming all gas", name, ret, left.ExecutionGas, err)
		}
		ret, left, err = call(authority)
		if err != nil || ret != nil || left.ExecutionGas != gas.ExecutionGas {
			t.Errorf("%s delegating account: ret %x, gas left %d, err %v; want empty code", name, ret, left.ExecutionGas, err)
		}
	}
	if bal := evm.StateDB.GetBalance(verifier); !bal.IsZero() {
		t.Errorf("verifier balance %v after halted calls, want 0", bal)
	}
	// Before Bogota the address is an ordinary account.
	if ret, _, err := newEVM(false).Call(caller, verifier, input, gas, new(uint256.Int)); err != nil || len(ret) != 32 {
		t.Errorf("pre-Bogota call: ret %x, err %v; want the code to run", ret, err)
	}
}

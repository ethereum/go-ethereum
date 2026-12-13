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
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/leansphincs"
	"github.com/ethereum/go-ethereum/params"
)

// protocolVerifier is an EIP-8141 protocol verifier: a reserved claim-only
// address, not a precompile. A proof frame evaluates it natively on the input
// key || msg || proof, and its claim holds if verify accepts the input and the
// frame's remaining gas covers gas. Any message call to the address halts.
type protocolVerifier struct {
	gas    uint64
	verify func(input []byte) bool
}

// protocolVerifiersBogota are the protocol verifiers active in Bogota.
var protocolVerifiersBogota = map[common.Address]protocolVerifier{
	params.Secp256k1VerifierAddress:   {gas: params.EcrecoverGas, verify: secp256k1Verifier},
	params.LeanSphincsVerifierAddress: {gas: params.LeanSphincsVerifyGas, verify: leanSphincsVerifier},
}

// IsProtocolVerifier reports whether addr is a protocol verifier under the
// active rules.
func (evm *EVM) IsProtocolVerifier(addr common.Address) bool {
	if !evm.chainRules.IsBogota {
		return false
	}
	_, ok := protocolVerifiersBogota[addr]
	return ok
}

var errCallToProtocolVerifier = errors.New("call to protocol verifier")

// claimOnly stands in for a protocol verifier on the precompile call path, so
// that every message call to the address fails, consuming the gas given to it
// and rolling back any value, whatever code or balance the address holds.
type claimOnly struct{}

func (claimOnly) RequiredGas(input []byte) uint64  { return 0 }
func (claimOnly) Run(input []byte) ([]byte, error) { return nil, errCallToProtocolVerifier }
func (claimOnly) Name() string                     { return "PROTOCOL_VERIFIER" }

// secp256k1Verifier implements the SECP256K1_VERIFIER protocol verifier: it
// reports whether proof, v || r || s with low s, is a secp256k1 signature of msg
// by the address key.
func secp256k1Verifier(input []byte) bool {
	if len(input) != 64+65 {
		return false
	}
	v, r, s := input[64], new(big.Int).SetBytes(input[65:97]), new(big.Int).SetBytes(input[97:129])
	if !crypto.ValidateSignatureValues(v, r, s, true) {
		return false
	}
	sig := append(bytes.Clone(input[65:129]), v)
	pub, err := crypto.Ecrecover(input[32:64], sig)
	if err != nil {
		return false
	}
	return bytes.Equal(input[:32], common.LeftPadBytes(crypto.Keccak256(pub[1:])[12:], 32))
}

// leanSphincsVerifier implements the LEANSPHINCS_VERIFIER protocol verifier: it
// reports whether proof, pk || signature, is a leanSPHINCS signature of msg,
// followed by zero bytes to the scheme's message size, by the public key pk
// whose hash, keccak256(pk), is key.
func leanSphincsVerifier(input []byte) bool {
	if len(input) != 64+leansphincs.PublicKeySize+leansphincs.SignatureSize {
		return false
	}
	pub := input[64 : 64+leansphincs.PublicKeySize]
	if !bytes.Equal(input[:32], crypto.Keccak256(pub)) {
		return false
	}
	msg := make([]byte, leansphincs.MessageSize)
	copy(msg, input[32:64])
	return leansphincs.Verify(pub, msg, input[64+leansphincs.PublicKeySize:])
}

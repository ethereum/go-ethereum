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

// ProtocolVerifier is an EIP-8141 protocol verifier: a reserved claim-only
// address, not a precompile. A proof frame evaluates it natively on the input
// key || msg || proof, and its claim holds if Verify accepts the input and the
// frame's remaining gas covers Gas. Any message call to the address halts.
type ProtocolVerifier struct {
	Gas    uint64
	Verify func(input []byte) bool
}

// protocolVerifiersBogota are the protocol verifiers active in Bogota.
var protocolVerifiersBogota = map[common.Address]ProtocolVerifier{
	params.Secp256k1VerifierAddress:   {Gas: params.Secp256k1VerifierGas, Verify: secp256k1Verifier},
	params.LeanSphincsVerifierAddress: {Gas: params.LeanSphincsVerifierGas, Verify: leanSphincsVerifier},
}

// LookupProtocolVerifier returns the protocol verifier at addr under the
// given rules, if any.
func LookupProtocolVerifier(rules params.Rules, addr common.Address) (ProtocolVerifier, bool) {
	if !rules.IsBogota {
		return ProtocolVerifier{}, false
	}
	v, ok := protocolVerifiersBogota[addr]
	return v, ok
}

// IsProtocolVerifier reports whether addr is a protocol verifier under the
// active rules.
func (evm *EVM) IsProtocolVerifier(addr common.Address) bool {
	_, ok := LookupProtocolVerifier(evm.chainRules, addr)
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
	if len(input) != params.FrameTxClaimLength+65 {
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
// reports whether proof, pk || signature, is a leanSPHINCS signature of msg
// followed by four zero bytes under the public key pk whose hash, keccak256(pk),
// is key.
func leanSphincsVerifier(input []byte) bool {
	if len(input) != params.FrameTxClaimLength+params.LeanSphincsPublicKeyLength+params.LeanSphincsSignatureLength {
		return false
	}
	pk := input[64 : 64+params.LeanSphincsPublicKeyLength]
	if !bytes.Equal(input[:32], crypto.Keccak256(pk)) {
		return false
	}
	var msg [leansphincs.MessageSize]byte
	copy(msg[:], input[32:64])
	return leansphincs.Verify(pk, msg[:], input[64+params.LeanSphincsPublicKeyLength:])
}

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
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/ethereum/go-ethereum/params"
)

// mldsaVerify implements the empty-context, pure ML-DSA verification operation
// specified by EIP-8355. The parameter set is selected by the precompile address,
// never by caller-controlled input.
type mldsaVerify struct {
	parameterSet uint
}

func (p *mldsaVerify) parameters() (publicKeySize, signatureSize int, baseGas uint64) {
	switch p.parameterSet {
	case 44:
		return mldsa44.PublicKeySize, mldsa44.SignatureSize, params.MLDSA44VerifyGas
	case 65:
		return mldsa65.PublicKeySize, mldsa65.SignatureSize, params.MLDSA65VerifyGas
	case 87:
		return mldsa87.PublicKeySize, mldsa87.SignatureSize, params.MLDSA87VerifyGas
	default:
		panic("unsupported ML-DSA parameter set")
	}
}

func (p *mldsaVerify) RequiredGas(input []byte) uint64 {
	pkLen, sigLen, baseGas := p.parameters()
	if len(input) <= pkLen+sigLen {
		return baseGas
	}
	messageLen := uint64(len(input) - pkLen - sigLen)
	return baseGas + params.MLDSAVerifyWordGas*((messageLen+31)/32)
}

func (p *mldsaVerify) Run(input []byte) ([]byte, error) {
	result := make([]byte, 32)
	pkLen, sigLen, _ := p.parameters()
	if len(input) < pkLen+sigLen {
		return result, nil
	}
	pkBytes := input[:pkLen]
	signature := input[pkLen : pkLen+sigLen]
	message := input[pkLen+sigLen:]
	var valid bool
	switch p.parameterSet {
	case 44:
		var pk mldsa44.PublicKey
		if err := pk.UnmarshalBinary(pkBytes); err != nil {
			return result, nil
		}
		valid = mldsa44.Verify(&pk, message, nil, signature)
	case 65:
		var pk mldsa65.PublicKey
		if err := pk.UnmarshalBinary(pkBytes); err != nil {
			return result, nil
		}
		valid = mldsa65.Verify(&pk, message, nil, signature)
	case 87:
		var pk mldsa87.PublicKey
		if err := pk.UnmarshalBinary(pkBytes); err != nil {
			return result, nil
		}
		valid = mldsa87.Verify(&pk, message, nil, signature)
	}
	if valid {
		result[31] = 1
	}
	return result, nil
}

func (p *mldsaVerify) Name() string {
	switch p.parameterSet {
	case 44:
		return "MLDSA44VERIFY"
	case 65:
		return "MLDSA65VERIFY"
	case 87:
		return "MLDSA87VERIFY"
	default:
		panic("unsupported ML-DSA parameter set")
	}
}

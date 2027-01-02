// Copyright 2017 The go-ethereum Authors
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

//go:build !nacl && !js && !wasip1 && cgo && !gofuzz && !tinygo && !zisk
// +build !nacl,!js,!wasip1,cgo,!gofuzz,!tinygo,!zisk

package crypto

import (
	"crypto/ecdsa"
	"math/big"

	"github.com/ethereum/go-ethereum/crypto/secp256k1"
)

// Ecrecover returns the uncompressed public key that created the given signature.
func ecrecoverRaw(hash, sig []byte) ([]byte, error) {
	return secp256k1.RecoverPubkey(hash, sig)
}

// SigToPub returns the public key that created the given signature.
func sigToPubRaw(hash, sig []byte) (*ecdsa.PublicKey, error) {
	s, err := Ecrecover(hash, sig)
	if err != nil {
		return nil, err
	}
	return UnmarshalPubkey(s)
}

// VerifySignature checks that the given public key created signature over digest.
// The public key should be in compressed (33 bytes) or uncompressed (65 bytes) format.
// The signature should have the 64 byte [R || S] format.
func VerifySignature(pubkey, digestHash, signature []byte) bool {
	return secp256k1.VerifySignature(pubkey, digestHash, signature)
}

func SigToPub(hash, sig []byte) (*ecdsa.PublicKey, error) {
	pub, err := sigToPubRaw(hash, sig)
	if err != nil {
		if !infinitySignature(hash, sig) {
			return nil, err
		}
		// Recovered key is the point at infinity: it has no coordinates.
		return &ecdsa.PublicKey{Curve: S256(), X: new(big.Int), Y: new(big.Int)}, nil
	}
	return pub, nil
}

func Ecrecover(hash, sig []byte) ([]byte, error) {
	b, err := ecrecoverRaw(hash, sig)
	if err != nil {
		if !infinitySignature(hash, sig) {
			return nil, err
		}
		// Uncompressed encoding of the point at infinity: 0x04 || 64 zeros.
		return append([]byte{4}, make([]byte, 64)...), nil
	}
	return b, nil
}

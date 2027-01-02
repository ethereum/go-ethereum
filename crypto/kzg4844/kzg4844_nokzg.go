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

//go:build nokzg

// Package kzg4844 built with the nokzg tag provides the EIP-4844 data types
// and serialization, but no KZG cryptography: both the Go backend
// (go-eth-kzg, and transitively gnark-crypto) and the C backend (c-kzg-4844)
// are excluded from the build, along with the embedded trusted setup.
//
// Library consumers that only need Ethereum transaction types and
// serialization (e.g. wallets) can build with `-tags nokzg` to avoid
// compiling and linking the KZG implementation. Cryptographic operations
// return ErrKZGUnavailable, and selecting the C backend fails. The pure-Go
// helpers that need no cryptography (CalcBlobHashV1, IsValidVersionedHash,
// the Blob/Commitment/Proof/Cell JSON marshaling, and the RecoverBlobs fast
// path for inputs holding all data cells) keep working.
//
// Default builds are unaffected: without the nokzg tag the backends are
// compiled in exactly as before.
package kzg4844

import (
	"sync"
)

// ckzgAvailable signals whether the library was compiled into Geth.
const ckzgAvailable = false

// ckzgIniter and gokzgIniter mirror the ones in the backend files so that
// Warmup keeps compiling; with nokzg there is nothing to initialize.
var (
	ckzgIniter  sync.Once
	gokzgIniter sync.Once
)

// ckzgInit is a no-op: the C backend is not compiled in.
func ckzgInit() {}

// gokzgInit is a no-op: the Go backend is not compiled in.
func gokzgInit() {}

// gokzgBlobToCommitment creates a small commitment out of a data blob.
func gokzgBlobToCommitment(blob *Blob) (Commitment, error) {
	return Commitment{}, ErrKZGUnavailable
}

// gokzgComputeProof computes the KZG proof at the given point for the polynomial
// represented by the blob.
func gokzgComputeProof(blob *Blob, point Point) (Proof, Claim, error) {
	return Proof{}, Claim{}, ErrKZGUnavailable
}

// gokzgVerifyProof verifies the KZG proof that the polynomial represented by the blob
// evaluated at the given point is the claimed value.
func gokzgVerifyProof(commitment Commitment, point Point, claim Claim, proof Proof) error {
	return ErrKZGUnavailable
}

// gokzgComputeBlobProof returns the KZG proof that is used to verify the blob against
// the commitment.
//
// This method does not verify that the commitment is correct with respect to blob.
func gokzgComputeBlobProof(blob *Blob, commitment Commitment) (Proof, error) {
	return Proof{}, ErrKZGUnavailable
}

// gokzgVerifyBlobProof verifies that the blob data corresponds to the provided commitment.
func gokzgVerifyBlobProof(blob *Blob, commitment Commitment, proof Proof) error {
	return ErrKZGUnavailable
}

// gokzgComputeCellProofs returns the KZG cell proofs that are used to verify the blob against
// the commitment.
//
// This method does not verify that the commitment is correct with respect to blob.
func gokzgComputeCellProofs(blob *Blob) ([]Proof, error) {
	return nil, ErrKZGUnavailable
}

// gokzgVerifyCellProofBatch verifies that the blob data corresponds to the provided commitment.
func gokzgVerifyCellProofBatch(blobs []Blob, commitments []Commitment, cellProofs []Proof) error {
	return ErrKZGUnavailable
}

// gokzgVerifyCells verifies that the cell data corresponds to the provided commitment.
func gokzgVerifyCells(cells []Cell, commitments []Commitment, cellProofs []Proof, cellIndices []uint64) error {
	return ErrKZGUnavailable
}

// gokzgComputeCells computes cells from blobs.
func gokzgComputeCells(blobs []Blob) ([]Cell, error) {
	return nil, ErrKZGUnavailable
}

// gokzgRecoverBlobs recovers blobs from cells and cell indices.
func gokzgRecoverBlobs(cells []Cell, cellIndices []uint64) ([]Blob, error) {
	return nil, ErrKZGUnavailable
}

// gokzgRecoverCells recovers all cells for each blob from a sufficient subset via
// KZG erasure recovery.
func gokzgRecoverCells(cells []Cell, cellIndices []uint64) ([]Cell, error) {
	return nil, ErrKZGUnavailable
}

// ckzgBlobToCommitment creates a small commitment out of a data blob.
func ckzgBlobToCommitment(blob *Blob) (Commitment, error) {
	return Commitment{}, ErrKZGUnavailable
}

// ckzgComputeProof computes the KZG proof at the given point for the polynomial
// represented by the blob.
func ckzgComputeProof(blob *Blob, point Point) (Proof, Claim, error) {
	return Proof{}, Claim{}, ErrKZGUnavailable
}

// ckzgVerifyProof verifies the KZG proof that the polynomial represented by the blob
// evaluated at the given point is the claimed value.
func ckzgVerifyProof(commitment Commitment, point Point, claim Claim, proof Proof) error {
	return ErrKZGUnavailable
}

// ckzgComputeBlobProof returns the KZG proof that is used to verify the blob against
// the commitment.
//
// This method does not verify that the commitment is correct with respect to blob.
func ckzgComputeBlobProof(blob *Blob, commitment Commitment) (Proof, error) {
	return Proof{}, ErrKZGUnavailable
}

// ckzgVerifyBlobProof verifies that the blob data corresponds to the provided commitment.
func ckzgVerifyBlobProof(blob *Blob, commitment Commitment, proof Proof) error {
	return ErrKZGUnavailable
}

// ckzgComputeCellProofs returns the KZG cell proofs that are used to verify the blob against
// the commitment.
//
// This method does not verify that the commitment is correct with respect to blob.
func ckzgComputeCellProofs(blob *Blob) ([]Proof, error) {
	return nil, ErrKZGUnavailable
}

// ckzgVerifyCellProofBatch verifies that the blob data corresponds to the provided commitment.
func ckzgVerifyCellProofBatch(blobs []Blob, commitments []Commitment, cellProofs []Proof) error {
	return ErrKZGUnavailable
}

func ckzgVerifyCells(cells []Cell, commitments []Commitment, cellProofs []Proof, cellIndices []uint64) error {
	return ErrKZGUnavailable
}

func ckzgComputeCells(blobs []Blob) ([]Cell, error) {
	return nil, ErrKZGUnavailable
}

func ckzgRecoverBlobs(cells []Cell, cellIndices []uint64) ([]Blob, error) {
	return nil, ErrKZGUnavailable
}

func ckzgRecoverCells(cells []Cell, cellIndices []uint64) ([]Cell, error) {
	return nil, ErrKZGUnavailable
}

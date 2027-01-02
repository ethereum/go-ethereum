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

package kzg4844

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
)

// TestNoKZGTypesAndSerialization verifies that the EIP-4844 data types and
// their JSON serialization keep working when the KZG backends are excluded.
func TestNoKZGTypesAndSerialization(t *testing.T) {
	var blob Blob
	for i := range blob {
		blob[i] = byte(i % 251)
	}
	enc, err := json.Marshal(&blob)
	if err != nil {
		t.Fatalf("failed to marshal blob: %v", err)
	}
	var decoded Blob
	if err := json.Unmarshal(enc, &decoded); err != nil {
		t.Fatalf("failed to unmarshal blob: %v", err)
	}
	if decoded != blob {
		t.Fatalf("blob mismatch after JSON round-trip")
	}
	commitment := Commitment{1, 2, 3}
	enc, err = json.Marshal(&commitment)
	if err != nil {
		t.Fatalf("failed to marshal commitment: %v", err)
	}
	var decodedCommitment Commitment
	if err := json.Unmarshal(enc, &decodedCommitment); err != nil {
		t.Fatalf("failed to unmarshal commitment: %v", err)
	}
	if decodedCommitment != commitment {
		t.Fatalf("commitment mismatch after JSON round-trip")
	}
	var cell Cell
	cell[0] = 0x42
	enc, err = json.Marshal(&cell)
	if err != nil {
		t.Fatalf("failed to marshal cell: %v", err)
	}
	var decodedCell Cell
	if err := json.Unmarshal(enc, &decodedCell); err != nil {
		t.Fatalf("failed to unmarshal cell: %v", err)
	}
	if decodedCell != cell {
		t.Fatalf("cell mismatch after JSON round-trip")
	}
}

// TestNoKZGPureHelpers verifies that the helpers that need no cryptography
// keep working when the KZG backends are excluded.
func TestNoKZGPureHelpers(t *testing.T) {
	var commit Commitment
	hash := CalcBlobHashV1(sha256.New(), &commit)
	if !IsValidVersionedHash(hash[:]) {
		t.Fatalf("expected valid versioned hash, got %x", hash)
	}
	if hash[0] != 0x01 {
		t.Fatalf("expected version byte 0x01, got %#x", hash[0])
	}
	if IsValidVersionedHash(make([]byte, 31)) {
		t.Fatalf("expected 31-byte hash to be invalid")
	}
	invalid := hash
	invalid[0] = 0x02
	if IsValidVersionedHash(invalid[:]) {
		t.Fatalf("expected version 0x02 hash to be invalid")
	}
}

// TestNoKZGCryptoUnavailable verifies that every KZG cryptographic operation
// fails with the explicit ErrKZGUnavailable instead of panicking or silently
// succeeding when the KZG backends are excluded.
func TestNoKZGCryptoUnavailable(t *testing.T) {
	blob := new(Blob)
	commit := Commitment{}
	proof := Proof{}
	point := Point{}
	claim := Claim{}

	if _, err := BlobToCommitment(blob); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("BlobToCommitment: expected ErrKZGUnavailable, got %v", err)
	}
	if _, _, err := ComputeProof(blob, point); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("ComputeProof: expected ErrKZGUnavailable, got %v", err)
	}
	if err := VerifyProof(commit, point, claim, proof); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("VerifyProof: expected ErrKZGUnavailable, got %v", err)
	}
	if _, err := ComputeBlobProof(blob, commit); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("ComputeBlobProof: expected ErrKZGUnavailable, got %v", err)
	}
	if err := VerifyBlobProof(blob, commit, proof); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("VerifyBlobProof: expected ErrKZGUnavailable, got %v", err)
	}
	if _, err := ComputeCellProofs(blob); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("ComputeCellProofs: expected ErrKZGUnavailable, got %v", err)
	}
	if err := VerifyCellProofs([]Blob{*blob}, []Commitment{commit}, make([]Proof, CellProofsPerBlob)); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("VerifyCellProofs: expected ErrKZGUnavailable, got %v", err)
	}
	if _, err := ComputeCells([]Blob{*blob}); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("ComputeCells: expected ErrKZGUnavailable, got %v", err)
	}
	if err := VerifyCells([]Cell{{}}, []Commitment{commit}, []Proof{proof}, []uint64{0}); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("VerifyCells: expected ErrKZGUnavailable, got %v", err)
	}
	// Only redundant cells: the pure-Go fast path does not apply, so the
	// erasure recovery must report the missing backend.
	redundant := make([]Cell, DataPerBlob)
	indices := make([]uint64, DataPerBlob)
	for i := range indices {
		indices[i] = uint64(DataPerBlob + i)
	}
	if _, err := RecoverBlobs(redundant, indices); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("RecoverBlobs: expected ErrKZGUnavailable, got %v", err)
	}
	if _, err := RecoverCells(redundant, indices); !errors.Is(err, ErrKZGUnavailable) {
		t.Fatalf("RecoverCells: expected ErrKZGUnavailable, got %v", err)
	}
}

// TestNoKZGBackendSelection verifies that selecting the C backend fails
// while selecting the (absent) Go backend and warming up are harmless no-ops.
func TestNoKZGBackendSelection(t *testing.T) {
	if err := SelectCKZG(true); err == nil {
		t.Fatalf("SelectCKZG(true): expected error, got nil")
	}
	if err := SelectCKZG(false); err != nil {
		t.Fatalf("SelectCKZG(false): unexpected error: %v", err)
	}
	if err := UseCKZG(true); err == nil {
		t.Fatalf("UseCKZG(true): expected error, got nil")
	}
	// Warmup must not panic when there is no backend to initialize.
	Warmup()
}

// TestNoKZGRecoverBlobsFastPath verifies that recovering blobs from a full
// set of data cells still works without any KZG code: it is a plain
// concatenation of the data cells.
func TestNoKZGRecoverBlobsFastPath(t *testing.T) {
	cells := make([]Cell, DataPerBlob)
	indices := make([]uint64, DataPerBlob)
	for i := range indices {
		indices[i] = uint64(i)
		cells[i][0] = byte(i)
	}
	blobs, err := RecoverBlobs(cells, indices)
	if err != nil {
		t.Fatalf("RecoverBlobs fast path: unexpected error: %v", err)
	}
	if len(blobs) != 1 {
		t.Fatalf("RecoverBlobs fast path: expected 1 blob, got %d", len(blobs))
	}
	for i := range DataPerBlob {
		if blobs[0][i*len(cells[i])] != byte(i) {
			t.Fatalf("RecoverBlobs fast path: blob byte %d mismatch", i)
		}
	}
}

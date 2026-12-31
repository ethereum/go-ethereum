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

package types

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
)

func testFrameTx(nonceKeys FrameNonceKeys) *FrameTx {
	return &FrameTx{
		ChainID:   uint256.NewInt(1),
		NonceKeys: nonceKeys,
		Frames:    []Frame{{Mode: ModeSender, Value: new(uint256.Int), GasLimits: Limits{Execution: 21000}}},
		Fees:      Fees{MaxFee: uint256.NewInt(1), MaxPriorityFeePerGas: uint256.NewInt(1)},
	}
}

// TestFrameTxNonceKeysDecode checks that a frame transaction with nonce keys is
// rejected while decoding, before the list is decoded: a 10 MiB payload that
// is nothing but nonce keys must not allocate in proportion to it.
func TestFrameTxNonceKeysDecode(t *testing.T) {
	// 33 bytes per key, 320k keys: a payload past 10 MiB.
	keys := make(FrameNonceKeys, 320_000)
	for i := range keys {
		keys[i] = new(uint256.Int).Lsh(uint256.NewInt(1), 255)
	}
	payload, err := NewTx(testFrameTx(keys)).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) < 10<<20 {
		t.Fatalf("payload is %d bytes, want over 10 MiB", len(payload))
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = new(Transaction).UnmarshalBinary(payload)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrFrameTxInvalidFormat) || !strings.Contains(err.Error(), errNonceKeysNotEmpty.Error()) {
		t.Fatalf("error %v, want %v: %v", err, ErrFrameTxInvalidFormat, errNonceKeysNotEmpty)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 64<<10 {
		t.Fatalf("decoding allocated %d bytes, want well under the %d byte payload", allocated, len(payload))
	}
	// The empty list still decodes.
	payload, _ = NewTx(testFrameTx(nil)).MarshalBinary()
	if err := new(Transaction).UnmarshalBinary(payload); err != nil {
		t.Fatalf("empty nonce keys: %v", err)
	}
	// A list that is not a list is a format error of its own.
	if err := rlp.DecodeBytes([]byte{0x01}, new(FrameNonceKeys)); err == nil {
		t.Fatal("non-list nonce keys decoded")
	}
}

// TestFrameTxFloorGas checks the calldata floor against frames encoded
// independently: the base cost and every byte of every frame as encoded in
// the payload, at the floor cost per byte, with no per-frame or value cost.
func TestFrameTxFloorGas(t *testing.T) {
	target := common.BytesToAddress([]byte("target"))
	frames := []Frame{
		{Mode: ModeProof, Value: new(uint256.Int), GasLimits: Limits{Execution: 5000}, Data: make([]byte, 64+100)},
		{Mode: ModeVerify, Flags: 1, Value: new(uint256.Int), GasLimits: Limits{Execution: 21000, State: 1000}},
		{Mode: ModeSender, Target: &target, Value: new(uint256.Int).Lsh(uint256.NewInt(1), 70), GasLimits: Limits{Execution: 1 << 32}, Data: []byte{0xff, 0, 0xff}},
		{Mode: ModeDefault, Target: &target, Value: new(uint256.Int), Data: []byte{0x01}},
	}
	var contentBytes uint64
	for i := range frames {
		enc, err := rlp.EncodeToBytes(&frames[i])
		if err != nil {
			t.Fatal(err)
		}
		contentBytes += uint64(len(enc))
	}
	want := params.FrameTxIntrinsicGas + params.FrameTxFloorGasPerByte*contentBytes
	have, err := FrameTxFloorGas(frames)
	if err != nil {
		t.Fatal(err)
	}
	if have != want {
		t.Fatalf("floor %d, want %d (%d content bytes)", have, want, contentBytes)
	}
	// Computing the floor materializes no encoding: the one allocation is
	// the handle of the pooled encoder buffer.
	if allocs := testing.AllocsPerRun(100, func() { FrameTxFloorGas(frames) }); allocs > 1 {
		t.Fatalf("floor computation allocates %v times, want at most 1", allocs)
	}
}

// TestFrameTxBlobNetworkWrapper checks that a blob-carrying frame transaction
// in its EIP-7594 network wrapper rlp([payload, wrapper_version, blobs,
// commitments, cell_proofs]) decodes into a FrameTx with its sidecar and
// round-trips back to the same bytes, while the canonical payload stays
// sidecar-less.
func TestFrameTxBlobNetworkWrapper(t *testing.T) {
	ftx := testFrameTx(nil)
	ftx.BlobVersionedHashes = []common.Hash{{0x01}}
	payload, err := rlp.EncodeToBytes(ftx)
	if err != nil {
		t.Fatal(err)
	}
	sc := &BlobTxSidecar{
		Version:     BlobSidecarVersion1,
		Blobs:       []kzg4844.Blob{{0x01}},
		Commitments: []kzg4844.Commitment{{0x02}},
		Proofs:      make([]kzg4844.Proof, kzg4844.CellProofsPerBlob),
	}
	for i := range sc.Proofs {
		sc.Proofs[i][0] = byte(i)
	}
	wrapped, err := rlp.EncodeToBytes(&frameTxWithBlobsV1{
		FrameTx:     ftx,
		Version:     sc.Version,
		Blobs:       sc.Blobs,
		Commitments: sc.Commitments,
		Proofs:      sc.Proofs,
	})
	if err != nil {
		t.Fatal(err)
	}
	wrappedTx := append([]byte{FrameTxType}, wrapped...)
	canonicalTx := append([]byte{FrameTxType}, payload...)

	// Network-wrapped decode.
	tx := new(Transaction)
	if err := tx.UnmarshalBinary(wrappedTx); err != nil {
		t.Fatalf("network-wrapped frame tx: %v", err)
	}
	if tx.Type() != FrameTxType {
		t.Fatalf("type %d, want %d", tx.Type(), FrameTxType)
	}
	got := tx.BlobTxSidecar()
	if got == nil {
		t.Fatal("sidecar lost in decode")
	}
	if got.Version != BlobSidecarVersion1 || len(got.Blobs) != 1 || len(got.Proofs) != kzg4844.CellProofsPerBlob {
		t.Fatalf("sidecar not preserved: version %d blobs %d proofs %d", got.Version, len(got.Blobs), len(got.Proofs))
	}
	if len(tx.BlobHashes()) != 1 || tx.BlobHashes()[0] != ftx.BlobVersionedHashes[0] {
		t.Fatalf("blob hashes %v, want %v", tx.BlobHashes(), ftx.BlobVersionedHashes)
	}
	if tx.Size() != uint64(len(wrappedTx)) {
		t.Fatalf("size %d, want %d", tx.Size(), len(wrappedTx))
	}
	enc, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(enc, wrappedTx) {
		t.Fatalf("round trip mismatch: got %d bytes, want %d", len(enc), len(wrappedTx))
	}

	// Stripping the sidecar yields the canonical payload.
	stripped := tx.WithoutBlobTxSidecar()
	if stripped.BlobTxSidecar() != nil {
		t.Fatal("sidecar survived WithoutBlobTxSidecar")
	}
	if stripped.Size() != uint64(len(canonicalTx)) {
		t.Fatalf("stripped size %d, want %d", stripped.Size(), len(canonicalTx))
	}
	enc, err = stripped.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(enc, canonicalTx) {
		t.Fatal("WithoutBlobTxSidecar did not produce the canonical payload")
	}

	// Attaching it again reproduces the network wrapper.
	restored, err := tx.WithBlobTxSidecar(sc).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, wrappedTx) {
		t.Fatal("WithBlobTxSidecar did not reproduce the network wrapper")
	}

	// The canonical payload decodes without a sidecar.
	plain := new(Transaction)
	if err := plain.UnmarshalBinary(canonicalTx); err != nil {
		t.Fatalf("canonical frame tx: %v", err)
	}
	if plain.BlobTxSidecar() != nil {
		t.Fatal("canonical payload decoded with a sidecar")
	}
	if plain.WithoutBlobTxSidecar() != plain {
		t.Fatal("WithoutBlobTxSidecar copied a sidecar-less transaction")
	}
	if _, ok := plain.WithBlobTxSidecar(sc).inner.(*FrameTx); !ok {
		t.Fatal("WithBlobTxSidecar lost the frame transaction type")
	}

	// The sidecar is deep-copied.
	if cpy := ftx.copy().(*FrameTx); cpy.Sidecar != nil {
		t.Fatal("copy of sidecar-less frame tx has a sidecar")
	}
	withSC := ftx.withSidecar(sc)
	cpy := withSC.copy().(*FrameTx)
	if cpy.Sidecar == withSC.Sidecar || cpy.Sidecar.Version != sc.Version {
		t.Fatal("copy shares the sidecar")
	}

	// Wrapper versions other than 1 are rejected.
	for _, version := range []byte{0, 2} {
		bad, err := rlp.EncodeToBytes([]any{rlp.RawValue(payload), version, sc.Blobs, sc.Commitments, sc.Proofs})
		if err != nil {
			t.Fatal(err)
		}
		badTx := append([]byte{FrameTxType}, bad...)
		err = new(Transaction).UnmarshalBinary(badTx)
		if !errors.Is(err, ErrFrameTxInvalidFormat) || !strings.Contains(err.Error(), "unsupported wrapper version") {
			t.Fatalf("wrapper version %d: error %v, want unsupported wrapper version", version, err)
		}
	}
}

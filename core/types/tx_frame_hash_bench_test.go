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

// This file compares ways of computing the EIP-8141 signature hash and
// identifying hash of a frame transaction. Each variant pairs an encoding
// with a hash function:
//
//	rlp        keccak(0x06 || rlp(elided tx)), the EIP-8141 definition; the
//	           witness hash is H(H(proof_1) || ... || H(proof_n)) and the
//	           identifying hash is H(0x06 || rlp([sig_hash, witness_hash])).
//	ssz-flat   the same structure, but the elided transaction is SSZ
//	           serialized instead of RLP encoded, and the outer hash is
//	           H(0x06 || sig_hash || witness_hash).
//	ssz-htr    SSZ hash_tree_root throughout: sig_hash is the root of the
//	           elided transaction, each proof digest is the root of the proof
//	           as a ByteList, witness_hash is the root of the digest list and
//	           the identifying hash is the root of (sig_hash, witness_hash).
//	ssz-htr-fp hash_tree_root for the transaction, but each proof digest is
//	           a flat H(proof), as in the rlp and ssz-flat variants.
//	ssz-prog   ssz-htr with every list and ByteList merkleized progressively
//	           (EIP-7916): a list's tree grows with its length instead of
//	           being padded to the depth of its limit.
//	ssz-prog-fp ssz-prog with flat proof digests.
//
// and H is one of keccak256, sha256, shake320 (a SHAKE sponge over
// Keccak-f[1600] with a 320-bit capacity, i.e. a 160-byte rate, 32-byte
// output) or shake256 (the standard 512-bit capacity, truncated to 32 bytes).
// For hash_tree_root, H is also the merkle node hash.
//
// The SSZ schema of the elided transaction:
//
//	SigFrameTx:  chain_id uint256, nonce_keys List[uint256, 16], nonce uint64,
//	             sender Bytes20, frames List[SigFrame, 64],
//	             fees Fees, blob_versioned_hashes List[Bytes32, 4096]
//	SigFrame:    mode uint8, flags uint8, target List[Bytes20, 1],
//	             limits Limits, value uint256, data FrameData
//	Limits:      execution uint64, state uint64
//	Fees:        max_fee uint256, max_priority_fee_per_gas uint256
//	FrameData:   Union[ByteList[2**24], ElidedProof]
//	ElidedProof: claim Bytes64, proof_length uint64
//
// Run:
//
//	go test ./core/types -run 'TestFrameHash' -v
//	go test ./core/types -run '^$' -bench 'BenchmarkFrameHash' -benchmem

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"math/bits"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/keccak"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	ssz "github.com/ferranbt/fastssz"
	"github.com/holiman/uint256"
	xsha3 "golang.org/x/crypto/sha3"
)

const (
	fhMaxNonceKeys  = 16
	fhMaxFrames     = params.FrameTxMaxFrames
	fhMaxBlobHashes = 4096
	fhMaxDataBytes  = 1 << 24
)

// digester is a 32-byte hash function. Reset starts a new message.
type digester interface {
	io.Writer
	Reset()
	sum(out *[32]byte)
	// blocks returns the number of permutation or compression calls the
	// function makes to hash an n-byte message.
	blocks(n int) int
}

type spongeDigester struct {
	crypto.KeccakState
	rate int
}

func (d *spongeDigester) sum(out *[32]byte) { d.KeccakState.Read(out[:]) }
func (d *spongeDigester) blocks(n int) int  { return n/d.rate + 1 }

type sha256Digester struct{ hash.Hash }

func (d *sha256Digester) sum(out *[32]byte) { d.Hash.Sum(out[:0]) }
func (d *sha256Digester) blocks(n int) int  { return (n + 8 + 64) / 64 }

type hashFunc struct {
	name string
	new  func() digester
}

var fhHashes = []hashFunc{
	{"keccak256", func() digester { return &spongeDigester{crypto.NewKeccakState(), 136} }},
	{"sha256", func() digester { return &sha256Digester{sha256.New()} }},
	{"shake320", func() digester {
		return &spongeDigester{keccak.NewShakeCapacity(320).(crypto.KeccakState), 160}
	}},
	{"shake256", func() digester {
		return &spongeDigester{keccak.NewShakeCapacity(512).(crypto.KeccakState), 136}
	}},
}

// countingDigester counts the messages, bytes and permutation or
// compression calls of the digester it wraps.
type countingDigester struct {
	digester
	cur                   int
	calls, bytes, nblocks int
}

func (d *countingDigester) Write(p []byte) (int, error) {
	d.cur += len(p)
	return d.digester.Write(p)
}

func (d *countingDigester) Reset() {
	d.cur = 0
	d.digester.Reset()
}

func (d *countingDigester) sum(out *[32]byte) {
	d.calls++
	d.bytes += d.cur
	d.nblocks += d.digester.blocks(d.cur)
	d.digester.sum(out)
}

// arena hands out scratch memory for one hash computation. Slices stay
// valid until reset, so nested merkleizations do not clobber each other.
type arena struct{ buf []byte }

func (a *arena) alloc(n int) []byte {
	if cap(a.buf)-len(a.buf) < n {
		a.buf = make([]byte, 0, max(2*cap(a.buf), n, 1<<16))
	}
	s := a.buf[len(a.buf) : len(a.buf)+n]
	a.buf = a.buf[:len(a.buf)+n]
	return s
}

func (a *arena) reset() { a.buf = a.buf[:0] }

// hasherEnv holds the state one variant needs: the hash function, its zero
// subtree roots and scratch memory.
type hasherEnv struct {
	h     digester
	zero  [41][32]byte
	arena arena
	ser   []byte
	// progressive merkleizes lists as EIP-7916 progressive lists.
	progressive bool
}

func newHasherEnv(h digester) *hasherEnv {
	e := &hasherEnv{h: h}
	for i := 1; i < len(e.zero); i++ {
		e.zero[i] = e.hash2(&e.zero[i-1], &e.zero[i-1])
	}
	return e
}

func (e *hasherEnv) hashBytes(parts ...[]byte) (out [32]byte) {
	e.h.Reset()
	for _, p := range parts {
		e.h.Write(p)
	}
	e.h.sum(&out)
	return out
}

func (e *hasherEnv) hash2(a, b *[32]byte) (out [32]byte) {
	e.h.Reset()
	e.h.Write(a[:])
	e.h.Write(b[:])
	e.h.sum(&out)
	return out
}

// merkleize returns the SSZ merkle root of data, read as zero-padded 32-byte
// chunks, in a tree with room for limit chunks.
func (e *hasherEnv) merkleize(data []byte, limit uint64) [32]byte {
	count := (len(data) + 31) / 32
	if uint64(count) > limit {
		panic(fmt.Sprintf("merkleize: %d chunks over limit %d", count, limit))
	}
	depth := 0
	if limit > 1 {
		depth = bits.Len64(limit - 1)
	}
	if count == 0 {
		return e.zero[depth]
	}
	if depth == 0 {
		var out [32]byte
		copy(out[:], data)
		return out
	}
	// Level 0 reads the caller's data, which may end in a partial chunk;
	// the levels above hash the layer below in place.
	var last [32]byte
	copy(last[:], data[(count-1)*32:])
	chunk := func(i int) []byte {
		if i == count-1 {
			return last[:]
		}
		return data[i*32 : i*32+32]
	}
	pairs := (count + 1) / 2
	layer := e.arena.alloc(pairs * 32)
	for i := 0; i < pairs; i++ {
		e.h.Reset()
		e.h.Write(chunk(2 * i))
		if 2*i+1 < count {
			e.h.Write(chunk(2*i + 1))
		} else {
			e.h.Write(e.zero[0][:])
		}
		e.h.sum((*[32]byte)(layer[i*32:]))
	}
	n := pairs
	for d := 1; d < depth; d++ {
		pairs = (n + 1) / 2
		for i := 0; i < pairs; i++ {
			e.h.Reset()
			e.h.Write(layer[2*i*32 : 2*i*32+32])
			if 2*i+1 < n {
				e.h.Write(layer[(2*i+1)*32 : (2*i+1)*32+32])
			} else {
				e.h.Write(e.zero[d][:])
			}
			e.h.sum((*[32]byte)(layer[i*32:]))
		}
		n = pairs
	}
	return [32]byte(layer[:32])
}

// merkleizeProgressive is EIP-7916's merkleize_progressive: the first
// numLeaves chunks form a right subtree, the rest recurse with four times as
// many leaves on the left.
func (e *hasherEnv) merkleizeProgressive(data []byte, numLeaves uint64) [32]byte {
	if len(data) == 0 {
		return e.zero[0]
	}
	n := min(uint64(len(data)), numLeaves*32)
	right := e.merkleize(data[:n], numLeaves)
	left := e.merkleizeProgressive(data[n:], numLeaves*4)
	return e.hash2(&left, &right)
}

// listRoot is the root of a list whose elements serialize to data, packed in
// chunks, with n elements and room for limit chunks.
func (e *hasherEnv) listRoot(data []byte, limit, n uint64) [32]byte {
	if e.progressive {
		return e.mixIn(e.merkleizeProgressive(data, 1), n)
	}
	return e.mixIn(e.merkleize(data, limit), n)
}

func (e *hasherEnv) mixIn(root [32]byte, n uint64) [32]byte {
	var c [32]byte
	binary.LittleEndian.PutUint64(c[:], n)
	return e.hash2(&root, &c)
}

func u64Chunk(v uint64) (c [32]byte) {
	binary.LittleEndian.PutUint64(c[:], v)
	return c
}

func u256Chunk(v *uint256.Int) (c [32]byte) {
	if v == nil {
		return c
	}
	for i := 0; i < 4; i++ {
		binary.LittleEndian.PutUint64(c[i*8:], v[i])
	}
	return c
}

func addrChunk(a common.Address) (c [32]byte) {
	copy(c[:], a[:])
	return c
}

func (e *hasherEnv) byteListRoot(data []byte, limitBytes uint64) [32]byte {
	return e.listRoot(data, (limitBytes+31)/32, uint64(len(data)))
}

func (e *hasherEnv) frameRoot(f *Frame) [32]byte {
	var fields [6 * 32]byte
	c := u64Chunk(f.Mode)
	copy(fields[0:], c[:])
	c = u64Chunk(f.Flags)
	copy(fields[32:], c[:])
	if f.Target == nil {
		c = e.mixIn(e.zero[0], 0)
	} else {
		c = e.mixIn(addrChunk(*f.Target), 1)
	}
	copy(fields[64:], c[:])
	l0, l1 := u64Chunk(f.GasLimits.Execution), u64Chunk(f.GasLimits.State)
	c = e.hash2(&l0, &l1)
	copy(fields[96:], c[:])
	c = u256Chunk(f.Value)
	copy(fields[128:], c[:])
	if f.Mode == ModeProof {
		claim, proof := splitProofData(f.Data)
		var claimRoot [32]byte
		if len(claim) == params.FrameTxClaimLength {
			claimRoot = e.hash2((*[32]byte)(claim[:32]), (*[32]byte)(claim[32:]))
		}
		plen := u64Chunk(uint64(len(proof)))
		c = e.mixIn(e.hash2(&claimRoot, &plen), 1)
	} else {
		c = e.mixIn(e.byteListRoot(f.Data, fhMaxDataBytes), 0)
	}
	copy(fields[160:], c[:])
	return e.merkleize(fields[:], 8)
}

// sszSigHash is hash_tree_root(SigFrameTx).
func (e *hasherEnv) sszSigHash(tx *FrameTx) [32]byte {
	var fields [7 * 32]byte
	c := u256Chunk(tx.ChainID)
	copy(fields[0:], c[:])

	keys := e.arena.alloc(len(tx.NonceKeys) * 32)
	for i, k := range tx.NonceKeys {
		c = u256Chunk(k)
		copy(keys[i*32:], c[:])
	}
	c = e.listRoot(keys, fhMaxNonceKeys, uint64(len(tx.NonceKeys)))
	copy(fields[32:], c[:])

	c = u64Chunk(tx.Nonce)
	copy(fields[64:], c[:])
	c = addrChunk(tx.Sender)
	copy(fields[96:], c[:])

	frames := e.arena.alloc(len(tx.Frames) * 32)
	for i := range tx.Frames {
		c = e.frameRoot(&tx.Frames[i])
		copy(frames[i*32:], c[:])
	}
	c = e.listRoot(frames, fhMaxFrames, uint64(len(tx.Frames)))
	copy(fields[128:], c[:])

	f0, f1 := u256Chunk(tx.Fees.MaxFee), u256Chunk(tx.Fees.MaxPriorityFeePerGas)
	c = e.hash2(&f0, &f1)
	copy(fields[160:], c[:])

	blobs := e.arena.alloc(len(tx.BlobVersionedHashes) * 32)
	for i, b := range tx.BlobVersionedHashes {
		copy(blobs[i*32:], b[:])
	}
	c = e.listRoot(blobs, fhMaxBlobHashes, uint64(len(tx.BlobVersionedHashes)))
	copy(fields[192:], c[:])

	return e.merkleize(fields[:], 8)
}

// sszSerializeSig appends the SSZ serialization of SigFrameTx to b.
func sszSerializeSig(b []byte, tx *FrameTx) []byte {
	le64 := func(b []byte, v uint64) []byte { return binary.LittleEndian.AppendUint64(b, v) }
	le32 := func(b []byte, v uint32) []byte { return binary.LittleEndian.AppendUint32(b, v) }
	u256 := func(b []byte, v *uint256.Int) []byte { c := u256Chunk(v); return append(b, c[:]...) }

	const fixed = 32 + 4 + 8 + 20 + 4 + 64 + 4
	start := len(b)
	b = u256(b, tx.ChainID)
	offKeys := len(b)
	b = le32(b, 0)
	b = le64(b, tx.Nonce)
	b = append(b, tx.Sender[:]...)
	offFrames := len(b)
	b = le32(b, 0)
	b = u256(b, tx.Fees.MaxFee)
	b = u256(b, tx.Fees.MaxPriorityFeePerGas)
	offBlobs := len(b)
	b = le32(b, 0)
	if len(b)-start != fixed {
		panic("bad fixed size")
	}

	binary.LittleEndian.PutUint32(b[offKeys:], uint32(len(b)-start))
	for _, k := range tx.NonceKeys {
		b = u256(b, k)
	}

	binary.LittleEndian.PutUint32(b[offFrames:], uint32(len(b)-start))
	listStart := len(b)
	b = append(b, make([]byte, 4*len(tx.Frames))...)
	for i := range tx.Frames {
		f := &tx.Frames[i]
		binary.LittleEndian.PutUint32(b[listStart+4*i:], uint32(len(b)-listStart))
		// SigFrame fixed part: mode, flags, target offset, limits, value,
		// data offset.
		fstart := len(b)
		b = append(b, byte(f.Mode), byte(f.Flags))
		offTarget := len(b)
		b = le32(b, 0)
		b = le64(b, f.GasLimits.Execution)
		b = le64(b, f.GasLimits.State)
		b = u256(b, f.Value)
		offData := len(b)
		b = le32(b, 0)
		binary.LittleEndian.PutUint32(b[offTarget:], uint32(len(b)-fstart))
		if f.Target != nil {
			b = append(b, f.Target[:]...)
		}
		binary.LittleEndian.PutUint32(b[offData:], uint32(len(b)-fstart))
		if f.Mode == ModeProof {
			claim, proof := splitProofData(f.Data)
			b = append(b, 1)
			b = append(b, claim...)
			b = le64(b, uint64(len(proof)))
		} else {
			b = append(b, 0)
			b = append(b, f.Data...)
		}
	}

	binary.LittleEndian.PutUint32(b[offBlobs:], uint32(len(b)-start))
	for _, h := range tx.BlobVersionedHashes {
		b = append(b, h[:]...)
	}
	return b
}

// variant computes the signature hash and identifying hash of tx.
type variant struct {
	name string
	run  func(e *hasherEnv, tx *FrameTx) (sig, id [32]byte)
}

var typePrefix = []byte{FrameTxType}

// flatWitness is H(H(proof_1) || ... || H(proof_n)).
func (e *hasherEnv) flatWitness(tx *FrameTx) [32]byte {
	var digests [fhMaxFrames * 32]byte
	n := 0
	for i := range tx.Frames {
		if tx.Frames[i].Mode != ModeProof {
			continue
		}
		_, proof := splitProofData(tx.Frames[i].Data)
		d := e.hashBytes(proof)
		copy(digests[n*32:], d[:])
		n++
	}
	return e.hashBytes(digests[:n*32])
}

// htrWitness is hash_tree_root(List[Bytes32, 64]) of the proof digests,
// each the hash_tree_root of the proof as a ByteList, or a flat H(proof).
func (e *hasherEnv) htrWitness(tx *FrameTx, flatProofs bool) [32]byte {
	var digests [fhMaxFrames * 32]byte
	n := 0
	for i := range tx.Frames {
		if tx.Frames[i].Mode != ModeProof {
			continue
		}
		_, proof := splitProofData(tx.Frames[i].Data)
		var d [32]byte
		if flatProofs {
			d = e.hashBytes(proof)
		} else {
			d = e.byteListRoot(proof, fhMaxDataBytes)
		}
		copy(digests[n*32:], d[:])
		n++
	}
	return e.listRoot(digests[:n*32], fhMaxFrames, uint64(n))
}

func (e *hasherEnv) rlpSigHash(tx *FrameTx) (out [32]byte) {
	frames := make([]elidedFrame, len(tx.Frames))
	for i := range tx.Frames {
		frame := &tx.Frames[i]
		frames[i] = elidedFrame{
			Mode:      frame.Mode,
			Flags:     frame.Flags,
			Target:    frame.Target,
			GasLimits: frame.GasLimits,
			Value:     frame.Value,
			Data:      frame.Data,
		}
		if frame.Mode == ModeProof {
			claim, proof := splitProofData(frame.Data)
			frames[i].Data = elidedProofData{Claim: claim, Length: uint64(len(proof))}
		}
	}
	e.h.Reset()
	e.h.Write(typePrefix)
	rlp.Encode(e.h, []any{tx.ChainID, tx.NonceKeys, tx.Nonce, tx.Sender, frames, tx.Fees, tx.BlobVersionedHashes})
	e.h.sum(&out)
	return out
}

var fhVariants = []variant{
	{"rlp", func(e *hasherEnv, tx *FrameTx) (sig, id [32]byte) {
		sig = e.rlpSigHash(tx)
		w := e.flatWitness(tx)
		// rlp([sig, w]) of two 32-byte strings is 0xf842 0xa0 sig 0xa0 w.
		e.h.Reset()
		e.h.Write([]byte{FrameTxType, 0xf8, 0x42, 0xa0})
		e.h.Write(sig[:])
		e.h.Write([]byte{0xa0})
		e.h.Write(w[:])
		e.h.sum(&id)
		return sig, id
	}},
	{"ssz-flat", func(e *hasherEnv, tx *FrameTx) (sig, id [32]byte) {
		e.ser = sszSerializeSig(append(e.ser[:0], FrameTxType), tx)
		sig = e.hashBytes(e.ser)
		w := e.flatWitness(tx)
		id = e.hashBytes(typePrefix, sig[:], w[:])
		return sig, id
	}},
	{"ssz-htr", func(e *hasherEnv, tx *FrameTx) (sig, id [32]byte) {
		sig = e.sszSigHash(tx)
		w := e.htrWitness(tx, false)
		return sig, e.hash2(&sig, &w)
	}},
	{"ssz-htr-fp", func(e *hasherEnv, tx *FrameTx) (sig, id [32]byte) {
		sig = e.sszSigHash(tx)
		w := e.htrWitness(tx, true)
		return sig, e.hash2(&sig, &w)
	}},
	{"ssz-prog", func(e *hasherEnv, tx *FrameTx) (sig, id [32]byte) {
		e.progressive = true
		defer func() { e.progressive = false }()
		sig = e.sszSigHash(tx)
		w := e.htrWitness(tx, false)
		return sig, e.hash2(&sig, &w)
	}},
	{"ssz-prog-fp", func(e *hasherEnv, tx *FrameTx) (sig, id [32]byte) {
		e.progressive = true
		defer func() { e.progressive = false }()
		sig = e.sszSigHash(tx)
		w := e.htrWitness(tx, true)
		return sig, e.hash2(&sig, &w)
	}},
}

// Workloads.

func fhFill(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

func fhProofFrame(verifier common.Address, key byte, proofLen int) Frame {
	data := make([]byte, 64+proofLen)
	data[31] = key
	for i := 64; i < len(data); i++ {
		data[i] = byte(i*7 + int(key))
	}
	return Frame{Mode: ModeProof, Target: &verifier, GasLimits: Limits{Execution: 20000}, Value: new(uint256.Int), Data: data}
}

func fhSenderFrame(to common.Address, dataLen int, fill byte) Frame {
	return Frame{Mode: ModeSender, Target: &to, GasLimits: Limits{Execution: 100000, State: 50000}, Value: new(uint256.Int), Data: fhFill(dataLen, fill)}
}

func fhTx(frames ...Frame) *FrameTx {
	return &FrameTx{
		ChainID:   uint256.NewInt(1),
		NonceKeys: []*uint256.Int{},
		Nonce:     7,
		Sender:    common.HexToAddress("0x1111111111111111111111111111111111111111"),
		Frames:    frames,
		Fees: Fees{
			MaxFee:               uint256.NewInt(1_000_000_000_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000),
		},
		BlobVersionedHashes: []common.Hash{},
	}
}

type workload struct {
	name string
	tx   *FrameTx
}

func fhWorkloads() []workload {
	token := common.HexToAddress("0x2222222222222222222222222222222222222222")
	big := make([]Frame, 64)
	for i := range big {
		big[i] = fhSenderFrame(token, 4061, 0xff)
	}
	batch := []Frame{fhProofFrame(params.LeanSphincsVerifierAddress, 1, 7740)}
	for i := 0; i < 5; i++ {
		batch = append(batch, fhSenderFrame(token, 260, byte(i+1)))
	}
	multi := []Frame{
		fhProofFrame(params.LeanSphincsVerifierAddress, 1, 7740),
		fhProofFrame(params.Secp256k1VerifierAddress, 2, 65),
		fhProofFrame(params.P256VerifierAddress, 3, 64),
	}
	for i := 0; i < 4; i++ {
		multi = append(multi, fhSenderFrame(token, 200, byte(i+1)))
	}
	pq := make([]Frame, 0, 17)
	for i := 0; i < 16; i++ {
		pq = append(pq, fhProofFrame(params.LeanSphincsVerifierAddress, byte(i+1), 7740))
	}
	pq = append(pq, fhSenderFrame(token, 68, 0xaa))
	return []workload{
		{"secp256k1-transfer", fhTx(fhProofFrame(params.Secp256k1VerifierAddress, 1, 65), fhSenderFrame(token, 68, 0xaa))},
		{"leansphincs-transfer", fhTx(fhProofFrame(params.LeanSphincsVerifierAddress, 1, 7740), fhSenderFrame(token, 68, 0xaa))},
		{"leansphincs-batch5x260", fhTx(batch...)},
		{"3proofs-4calls", fhTx(multi...)},
		{"16-leansphincs-proofs", fhTx(pq...)},
		{"64x4061-calldata", fhTx(big...)},
	}
}

// Correctness.

// TestFrameHashRLPMatchesGeth checks that the rlp/keccak256 variant is the
// EIP-8141 hash: it agrees with FrameTx.hash on every workload and with the
// EIP's transaction hash vectors.
func TestFrameHashRLPMatchesGeth(t *testing.T) {
	e := newHasherEnv(fhHashes[0].new())
	for _, w := range fhWorkloads() {
		if err := w.tx.ValidateStatic(); err != nil {
			t.Errorf("%s: not statically valid: %v", w.name, err)
		}
		sig, id := fhVariants[0].run(e, w.tx)
		if want := w.tx.sigHash(nil); common.Hash(sig) != want {
			t.Errorf("%s: sig hash %x, geth %x", w.name, sig, want)
		}
		if want := w.tx.hash(); common.Hash(id) != want {
			t.Errorf("%s: tx hash %x, geth %x", w.name, id, want)
		}
	}
	raw, err := os.ReadFile("testdata/eip8141_tx_hash_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name           string        `json:"name"`
		RawTransaction hexutil.Bytes `json:"rawTransaction"`
		SigHash        common.Hash   `json:"sigHash"`
		TxHash         common.Hash   `json:"txHash"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		var tx Transaction
		if err := tx.UnmarshalBinary(v.RawTransaction); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		sig, id := fhVariants[0].run(e, tx.inner.(*FrameTx))
		if common.Hash(sig) != v.SigHash || common.Hash(id) != v.TxHash {
			t.Errorf("%s: got sig %x id %x, want sig %x id %x", v.Name, sig, id, v.SigHash, v.TxHash)
		}
	}
}

// TestFrameHashShake checks the SHAKE sponges against x/crypto: capacity
// 512 is SHAKE256 and capacity 256 is SHAKE128, both truncated to 32 bytes.
func TestFrameHashShake(t *testing.T) {
	for _, n := range []int{0, 1, 135, 136, 159, 160, 161, 1000} {
		msg := fhFill(n, 0x5a)
		var want, got [32]byte
		xsha3.ShakeSum256(want[:], msg)
		h := keccak.NewShakeCapacity(512)
		h.Write(msg)
		if !bytes.Equal(h.Sum(nil), want[:]) {
			t.Errorf("shake256 len %d mismatch", n)
		}
		xsha3.ShakeSum128(want[:], msg)
		h = keccak.NewShakeCapacity(256)
		h.Write(msg)
		if !bytes.Equal(h.Sum(nil), want[:]) {
			t.Errorf("shake128 len %d mismatch", n)
		}
		// The digester's Read path must agree with Sum.
		d := fhHashes[2].new()
		d.Reset()
		d.Write(msg)
		d.sum(&got)
		h = keccak.NewShakeCapacity(320)
		h.Write(msg)
		if !bytes.Equal(h.Sum(nil), got[:]) {
			t.Errorf("shake320 len %d: Read and Sum disagree", n)
		}
	}
}

// fastsszSigHash is hash_tree_root(SigFrameTx) with sha256, built with
// fastssz's hasher as an independent reference.
func fastsszSigHash(tx *FrameTx) [32]byte {
	hh := ssz.NewHasher()
	u256 := func(v *uint256.Int) { c := u256Chunk(v); hh.AppendBytes32(c[:]) }
	byteList := func(b []byte, limit uint64) {
		idx := hh.Index()
		hh.Append(b)
		hh.MerkleizeWithMixin(idx, uint64(len(b)), (limit+31)/32)
	}
	top := hh.Index()
	u256(tx.ChainID)
	{
		idx := hh.Index()
		for _, k := range tx.NonceKeys {
			u256(k)
		}
		hh.MerkleizeWithMixin(idx, uint64(len(tx.NonceKeys)), fhMaxNonceKeys)
	}
	hh.PutUint64(tx.Nonce)
	hh.PutBytes(tx.Sender[:])
	{
		idx := hh.Index()
		for i := range tx.Frames {
			f := &tx.Frames[i]
			fidx := hh.Index()
			hh.PutUint64(f.Mode)
			hh.PutUint64(f.Flags)
			{
				tidx := hh.Index()
				if f.Target != nil {
					hh.PutBytes(f.Target[:])
					hh.MerkleizeWithMixin(tidx, 1, 1)
				} else {
					hh.MerkleizeWithMixin(tidx, 0, 1)
				}
			}
			{
				lidx := hh.Index()
				hh.PutUint64(f.GasLimits.Execution)
				hh.PutUint64(f.GasLimits.State)
				hh.Merkleize(lidx)
			}
			u256(f.Value)
			{
				didx := hh.Index()
				if f.Mode == ModeProof {
					claim, proof := splitProofData(f.Data)
					eidx := hh.Index()
					hh.PutBytes(claim)
					hh.PutUint64(uint64(len(proof)))
					hh.Merkleize(eidx)
					hh.MerkleizeWithMixin(didx, 1, 0)
				} else {
					byteList(f.Data, fhMaxDataBytes)
					hh.MerkleizeWithMixin(didx, 0, 0)
				}
			}
			hh.Merkleize(fidx)
		}
		hh.MerkleizeWithMixin(idx, uint64(len(tx.Frames)), fhMaxFrames)
	}
	{
		fidx := hh.Index()
		u256(tx.Fees.MaxFee)
		u256(tx.Fees.MaxPriorityFeePerGas)
		hh.Merkleize(fidx)
	}
	{
		idx := hh.Index()
		for _, b := range tx.BlobVersionedHashes {
			hh.Append(b[:])
		}
		hh.MerkleizeWithMixin(idx, uint64(len(tx.BlobVersionedHashes)), fhMaxBlobHashes)
	}
	hh.Merkleize(top)
	root, err := hh.HashRoot()
	if err != nil {
		panic(err)
	}
	return root
}

// TestFrameHashSSZReference checks the sha256 hash_tree_root against
// fastssz, and the serializer against the offsets the schema implies.
func TestFrameHashSSZReference(t *testing.T) {
	e := newHasherEnv(fhHashes[1].new())
	works := fhWorkloads()
	// Add a transaction with nonce keys, blob hashes and a nil target.
	extra := fhTx(fhProofFrame(params.Secp256k1VerifierAddress, 1, 65), fhSenderFrame(common.Address{}, 33, 1))
	extra.Frames[1].Target = nil
	extra.NonceKeys = []*uint256.Int{uint256.NewInt(5), uint256.NewInt(6)}
	extra.BlobVersionedHashes = []common.Hash{{1}, {2}, {3}}
	works = append(works, workload{"extra", extra})
	for _, w := range works {
		e.arena.reset()
		if got, want := e.sszSigHash(w.tx), fastsszSigHash(w.tx); got != want {
			t.Errorf("%s: sig root %x, fastssz %x", w.name, got, want)
		}
		ser := sszSerializeSig(nil, w.tx)
		size := 136 + 32*len(w.tx.NonceKeys) + 32*len(w.tx.BlobVersionedHashes)
		for i := range w.tx.Frames {
			f := &w.tx.Frames[i]
			size += 4 + 58 + 1
			if f.Target != nil {
				size += 20
			}
			if f.Mode == ModeProof {
				size += 72
			} else {
				size += len(f.Data)
			}
		}
		if len(ser) != size {
			t.Errorf("%s: serialized %d bytes, want %d", w.name, len(ser), size)
		}
	}
}

// TestFrameHashProgressive checks merkleizeProgressive against a direct
// transcription of EIP-7916's definition.
func TestFrameHashProgressive(t *testing.T) {
	e := newHasherEnv(fhHashes[1].new())
	var ref func(chunks [][32]byte, numLeaves int) [32]byte
	ref = func(chunks [][32]byte, numLeaves int) [32]byte {
		if len(chunks) == 0 {
			return [32]byte{}
		}
		k := min(len(chunks), numLeaves)
		// merkleize(chunks[:k], numLeaves): pad to numLeaves and fold.
		layer := make([][32]byte, numLeaves)
		copy(layer, chunks[:k])
		for len(layer) > 1 {
			next := make([][32]byte, len(layer)/2)
			for i := range next {
				next[i] = sha256.Sum256(append(layer[2*i][:], layer[2*i+1][:]...))
			}
			layer = next
		}
		left := ref(chunks[k:], numLeaves*4)
		return sha256.Sum256(append(left[:], layer[0][:]...))
	}
	for _, n := range []int{0, 1, 2, 5, 21, 22, 85, 86, 400} {
		data := fhFill(n*32, 0)
		chunks := make([][32]byte, n)
		for i := range chunks {
			chunks[i][0], chunks[i][31] = byte(i), byte(i>>8)
			copy(data[i*32:], chunks[i][:])
		}
		if got, want := e.merkleizeProgressive(data, 1), ref(chunks, 1); got != want {
			t.Errorf("%d chunks: %x, want %x", n, got, want)
		}
	}
}

// TestFrameHashCost prints, per workload and variant, the number of hash
// invocations, the bytes they absorb and the permutation or compression
// calls they make. Run with -v.
func TestFrameHashCost(t *testing.T) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n%-24s %-12s %-10s %7s %9s %8s\n", "workload", "variant", "hash", "calls", "bytes", "blocks")
	for _, w := range fhWorkloads() {
		enc, err := NewTx(w.tx).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		rlpLen := len(enc)
		// The hegota-devnet-0 calldata floor: 12000 + 64 per encoded frame byte.
		floor := uint64(12000)
		for i := range w.tx.Frames {
			fb, _ := rlp.EncodeToBytes(&w.tx.Frames[i])
			floor += 64 * uint64(len(fb))
		}
		fmt.Fprintf(&sb, "# %s: %d frames, rlp payload %d bytes, devnet floor gas %d\n", w.name, len(w.tx.Frames), rlpLen, floor)
		for _, v := range fhVariants {
			for _, h := range fhHashes {
				cd := &countingDigester{digester: h.new()}
				e := newHasherEnv(cd)
				cd.calls, cd.bytes, cd.nblocks = 0, 0, 0
				v.run(e, w.tx)
				fmt.Fprintf(&sb, "%-24s %-12s %-10s %7d %9d %8d\n", w.name, v.name, h.name, cd.calls, cd.bytes, cd.nblocks)
			}
		}
	}
	t.Log(sb.String())
}

// Benchmarks.

// BenchmarkFrameHashGeth measures the client's own FrameTx.hash.
func BenchmarkFrameHashGeth(b *testing.B) {
	for _, w := range fhWorkloads() {
		b.Run(w.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				w.tx.hash()
			}
		})
	}
}

// BenchmarkFrameHash measures computing both the signature hash and the
// identifying hash, per workload, variant and hash function.
func BenchmarkFrameHash(b *testing.B) {
	for _, w := range fhWorkloads() {
		for _, v := range fhVariants {
			for _, h := range fhHashes {
				b.Run(w.name+"/"+v.name+"/"+h.name, func(b *testing.B) {
					e := newHasherEnv(h.new())
					v.run(e, w.tx) // warm the scratch buffers
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						e.arena.reset()
						v.run(e, w.tx)
					}
				})
			}
		}
	}
}

// BenchmarkFrameHashPrimitive measures the raw hash functions on one
// 64-byte merkle node and on a 7740-byte leanSPHINCS signature.
func BenchmarkFrameHashPrimitive(b *testing.B) {
	for _, n := range []int{64, 7740} {
		msg := fhFill(n, 0x5a)
		for _, h := range fhHashes {
			b.Run(fmt.Sprintf("%d/%s", n, h.name), func(b *testing.B) {
				d := h.new()
				var out [32]byte
				b.SetBytes(int64(n))
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					d.Reset()
					d.Write(msg)
					d.sum(&out)
				}
			})
		}
	}
}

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

package leansphincs

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

// The test vectors are made with evm/sphincs.py of ethereum/lean-sphincs at
// commit 27c690a4, the Python reference of formal/Scheme/Spec.lean:
// python_known_answer.json is its key of the zero seed with the standard
// profile signing the message 0x00..0x27, and python_vectors.json has the
// standard keys of the seeds Keccak-256("leanSPHINCS key 0") and ("... key 1")
// signing the messages SHAKE256("leanSPHINCS message i", 40), followed by
// signatures of key 1 that the reference rejects: a WOTS+C counter of layer 0
// whose digits sum below or above the target, and one bit of the public key's
// root flipped before signing. eip8141_mixed_signatures.json is the
// leanSPHINCS proof frame of EIP-8141's mixed-signatures.json vector.

type vector struct {
	Name  string `json:"name"`
	Pub   string `json:"pub"`
	Msg   string `json:"msg"`
	Sig   string `json:"sig"`
	Valid bool   `json:"valid"`
}

func loadJSON(t testing.TB, file string, v any) {
	t.Helper()
	data, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func knownAnswer(t testing.TB) (seed, pub, msg, sig []byte) {
	var kat struct{ Seed, Pk, Msg, Sig string }
	loadJSON(t, "python_known_answer.json", &kat)
	return unhex(t, kat.Seed), unhex(t, kat.Pk), unhex(t, kat.Msg), unhex(t, kat.Sig)
}

func TestPythonVectors(t *testing.T) {
	var vectors []vector
	loadJSON(t, "python_vectors.json", &vectors)
	for _, v := range vectors {
		if got := Verify(unhex(t, v.Pub), unhex(t, v.Msg), unhex(t, v.Sig)); got != v.Valid {
			t.Errorf("%s: Verify = %v, want %v", v.Name, got, v.Valid)
		}
	}
}

// TestLeanSphincsMixedSignatures verifies the leanSPHINCS proof frame of the
// EIP-8141 mixed signature vector: the frame carries 40 zero bytes for msg, so
// the resolved claim is k (40) || m (40) || public key || wideSigHash, and the
// proof is the signature of wideSigHash.
func TestLeanSphincsMixedSignatures(t *testing.T) {
	var v struct{ WideSigHash, Claim, Proof string }
	loadJSON(t, "eip8141_mixed_signatures.json", &v)
	claim, sig := unhex(t, v.Claim[2:]), unhex(t, v.Proof[2:])
	if len(claim) != 2+PublicKeySize+MessageSize || claim[0] != PublicKeySize || claim[1] != MessageSize {
		t.Fatalf("claim %x is not k (40) || m (40) || key || msg", claim)
	}
	pub, msg := claim[2:2+PublicKeySize], claim[2+PublicKeySize:]
	if !bytes.Equal(msg, unhex(t, v.WideSigHash[2:])) {
		t.Fatalf("resolved msg %x, want wideSigHash %s", msg, v.WideSigHash)
	}
	if !Verify(pub, msg, sig) {
		t.Fatal("the mixed signature vector's leanSPHINCS proof does not verify")
	}
	if Verify(pub, append(bytes.Clone(msg[:32]), make([]byte, 8)...), sig) {
		t.Fatal("the proof verifies the 32-byte signature hash padded with zeros")
	}
}

func TestKnownAnswer(t *testing.T) {
	seed, pub, msg, sig := knownAnswer(t)
	key, err := GenerateKey(seed, Standard)
	if err != nil {
		t.Fatal(err)
	}
	if got := key.PublicKey(); !bytes.Equal(got, pub) {
		t.Fatalf("public key %x, want %x", got, pub)
	}
	got, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, sig) {
		t.Fatal("signature differs from the reference")
	}
	if !Verify(pub, msg, got) {
		t.Fatal("known answer does not verify")
	}
}

func TestMalformed(t *testing.T) {
	_, pub, msg, sig := knownAnswer(t)
	for name, in := range map[string][3][]byte{
		"short key":       {pub[1:], msg, sig},
		"long message":    {pub, append(msg, 0), sig},
		"short signature": {pub, msg, sig[1:]},
		"long signature":  {pub, msg, append(sig, 0)},
	} {
		if Verify(in[0], in[1], in[2]) {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := GenerateKey(make([]byte, 31), Standard); err == nil {
		t.Error("short seed accepted")
	}
	if _, err := GenerateKey(make([]byte, SeedSize), 11); err == nil {
		t.Error("unknown profile accepted")
	}
}

// countingState counts the Keccak-f[1600] permutations a Keccak-256 hash
// performs: len/136 + 1.
type countingState struct {
	crypto.KeccakState
	written, perms int
}

func (c *countingState) Reset() {
	c.written = 0
	c.KeccakState.Reset()
}

func (c *countingState) Write(p []byte) (int, error) {
	c.written += len(p)
	return c.KeccakState.Write(p)
}

func (c *countingState) Read(p []byte) (int, error) {
	c.perms += c.written/136 + 1
	return c.KeccakState.Read(p)
}

// TestVerifyCost checks the 920 permutations per verification that EIP-8141
// prices (one for the digest, 190 for FORS, 699 for the three WOTS+C keys and
// 30 for their authentication paths), and that verification barely allocates.
func TestVerifyCost(t *testing.T) {
	_, pub, msg, sig := knownAnswer(t)
	h := newHasher(pub[:n])
	counter := &countingState{KeccakState: h.kh}
	h.kh = counter
	if !verify(h, pub, msg, sig) {
		t.Fatal("known answer does not verify")
	}
	if counter.perms != 920 {
		t.Errorf("verify used %d permutations, want 920", counter.perms)
	}
	if allocs := testing.AllocsPerRun(10, func() { Verify(pub, msg, sig) }); allocs > 2 {
		t.Errorf("Verify allocates %v times, want at most 2", allocs)
	}
}

func BenchmarkVerify(b *testing.B) {
	_, pub, msg, sig := knownAnswer(b)
	for b.Loop() {
		Verify(pub, msg, sig)
	}
}

func BenchmarkSign(b *testing.B) {
	seed, _, msg, _ := knownAnswer(b)
	key, err := GenerateKey(seed, Standard)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		key.Sign(msg)
	}
}

func BenchmarkGenerateKey(b *testing.B) {
	seed := make([]byte, SeedSize)
	for b.Loop() {
		GenerateKey(seed, Standard)
	}
}

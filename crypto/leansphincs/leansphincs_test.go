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

// The test vectors come from ethereum/lean-sphincs at commit 164608f, whose
// scheme is that of commit e03316d, the one EIP-8141 pins:
// python_vectors.json are the test_python_* cases of evm/test/LeanSphincs.t.sol,
// and python_known_answer.json is evm/sphincs.py's key of the zero seed with
// the standard profile signing the message 0x00..0x23. eels_vectors.json is
// tests/bogota/eip8141_frame_transactions/leansphincs_vectors.json of
// ethereum/execution-specs at commit 58942c65b, signatures py-lean-pq 0.23.0b3
// made at a counter, leaf or digit sum a signer does not use.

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

func TestEELSVectors(t *testing.T) {
	var vectors []struct {
		Name      string `json:"name"`
		PublicKey string `json:"publicKey"`
		Message   string `json:"message"`
		Signature string `json:"signature"`
		Valid     bool   `json:"valid"`
	}
	loadJSON(t, "eels_vectors.json", &vectors)
	for _, v := range vectors {
		if got := Verify(unhex(t, v.PublicKey[2:]), unhex(t, v.Message[2:]), unhex(t, v.Signature[2:])); got != v.Valid {
			t.Errorf("%s: Verify = %v, want %v", v.Name, got, v.Valid)
		}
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

// TestVerifyCost checks the reference's 829 permutations per verification
// (scripts/scheme.py), and that verification barely allocates.
func TestVerifyCost(t *testing.T) {
	_, pub, msg, sig := knownAnswer(t)
	h := newHasher(pub[:n])
	counter := &countingState{KeccakState: h.kh}
	h.kh = counter
	if !verify(h, pub, msg, sig) {
		t.Fatal("known answer does not verify")
	}
	if counter.perms != 829 {
		t.Errorf("verify used %d permutations, want 829", counter.perms)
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

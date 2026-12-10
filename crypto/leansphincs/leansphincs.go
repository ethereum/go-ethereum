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

// Package leansphincs implements leanSPHINCS, the stateless hash-based
// post-quantum signature scheme proposed for Ethereum transactions.
//
// leanSPHINCS is SLH-DSA (FIPS 205) over Keccak-256 truncated to 18 bytes,
// with a WOTS+C one-time signature, a FORS few-time signature of 16 trees of
// height 10, and a three-layer hypertree of heights 5, 5 and 18. A key keeps
// only the first 2^b leaves of its top tree, the rest being replaced by
// pseudorandom surrogates, and grinds the randomizer of each signature into
// them. The package does not count signatures: a key must stay within the
// limit of its profile.
//
// The reference is the Lean specification in ethereum/lean-sphincs, module
// Scheme/Spec.lean, which evm/sphincs.py there follows.
package leansphincs

import (
	"bytes"
	"errors"
)

// Sizes of the scheme's byte strings.
const (
	SeedSize      = 32    // secret seed; everything else derives from it
	MessageSize   = 36    // a message
	PublicKeySize = 2 * n // P || root
	SignatureSize = n + forsSigSize + 3*(wotsSigSize) + (5+5+18)*n
)

// Profile is the height b of the subtree of the top tree a key keeps. It sets
// the cost of key generation and the number of messages a key may sign.
type Profile int

const (
	// Standard keys keep 2^10 top leaves and may sign 340,000 messages.
	Standard Profile = 10
	// Automated keys keep all 2^18 top leaves and may sign 32,610,000
	// messages; key generation takes about 145 million permutations.
	Automated Profile = 18
)

const (
	layers   = 3
	topLayer = layers - 1
	maxTries = 1<<32 - 1 // each search of the signer stops after 2^32 attempts

	tag     = "leanSPHINCS"
	context = "leanSPHINCS:n18:h5.5.18:k16a10w16v36T340"
)

// layerHeights are the heights of the hypertree layers, bottom first.
var layerHeights = [layers]uint32{5, 5, 18}

// frame is FIPS 205's framing of a message under the context:
// 0x00 || len(context) || context.
var frame = append([]byte{0, byte(len(context))}, context...)

var (
	errSeedSize    = errors.New("leansphincs: seed must be 32 bytes")
	errMessageSize = errors.New("leansphincs: message must be 36 bytes")
	errProfile     = errors.New("leansphincs: unknown profile")
	errGrind       = errors.New("leansphincs: search exhausted")
)

// position returns the tree and leaf of the hypertree index at a layer.
func position(index uint32, layer int) (tree uint64, leaf uint32) {
	e := index
	for l := range layer {
		e >>= layerHeights[l]
	}
	return uint64(e >> layerHeights[layer]), e & (1<<layerHeights[layer] - 1)
}

// digest is FIPS 205's H_msg, Keccak-256(R || P || root || frame || m): its
// first 160 bits are the FORS indices, 10 bits each, and the next 28 bits the
// hypertree index, bottom layer lowest.
func (h *hasher) digest(r, pub, msg []byte) (index uint32, indices [forsTrees]uint32) {
	h.kh.Reset()
	h.kh.Write(r)
	h.kh.Write(pub)
	h.kh.Write(frame)
	h.kh.Write(msg)
	h.kh.Read(h.out[:]) //nolint:errcheck
	d := &h.out
	for c := range indices {
		bit := c * forsHeight
		w := uint32(d[bit/8])<<16 | uint32(d[bit/8+1])<<8 | uint32(d[bit/8+2])
		indices[c] = w >> (24 - forsHeight - bit%8) & (1<<forsHeight - 1)
	}
	index = (uint32(d[20])<<16|uint32(d[21])<<8|uint32(d[22]))&(1<<23-1)<<5 | uint32(d[23])&(1<<5-1)
	return index, indices
}

// Verify reports whether sig is a valid leanSPHINCS signature of msg under
// the public key pub. It returns false for any malformed input.
func Verify(pub, msg, sig []byte) bool {
	if len(pub) != PublicKeySize || len(msg) != MessageSize || len(sig) != SignatureSize {
		return false
	}
	return verify(newHasher(pub[:n]), pub, msg, sig)
}

func verify(h *hasher, pub, msg, sig []byte) bool {
	index, indices := h.digest(sig[:n], pub, msg)
	tree, leaf := position(index, 0)
	m := h.forsPkFromSig(tree, leaf, &indices, sig[n:n+forsSigSize])
	at := n + forsSigSize
	for layer := range layers {
		tree, leaf := position(index, layer)
		var ok bool
		if m, ok = h.wotsPkFromSig(byte(layer), tree, leaf, &m, sig[at:at+wotsSigSize]); !ok {
			return false
		}
		at += wotsSigSize
		height := int(layerHeights[layer]) * n
		m = h.climb(m, leaf, sig[at:at+height], func(z, i uint32) {
			h.setAdrs(byte(layer), tree, adrsTree, 0, z, i)
		})
		at += height
	}
	return bytes.Equal(m[:], pub[n:])
}

// PrivateKey is a leanSPHINCS signing key: its seed and the nodes of the kept
// subtree of its top tree.
type PrivateKey struct {
	seed       [SeedSize]byte
	pub        [PublicKeySize]byte
	prf        [32]byte
	profile    Profile
	kept       [][]node // levels of the kept subtree, leaves first
	surrogates []node   // the top tree's nodes above the kept subtree, by height
}

// GenerateKey derives the key of the profile from a 32-byte secret seed. The
// profile changes the public key.
func GenerateKey(seed []byte, profile Profile) (*PrivateKey, error) {
	if len(seed) != SeedSize {
		return nil, errSeedSize
	}
	if profile != Standard && profile != Automated {
		return nil, errProfile
	}
	k := &PrivateKey{profile: profile}
	copy(k.seed[:], seed)

	// P and the message PRF key: SHAKE256(tag || 0^6 || b || ADRSc(type 9) || seed),
	// the profile in P's place.
	h := newHasher(nil)
	copy(h.buf[:n], tag)
	h.buf[n-1] = byte(profile)
	h.setAdrs(0, 0, adrsKeys, 0, 0, 0)
	var o [n + 32]byte
	h.secrets(seed, o[:])
	copy(h.buf[:n], o[:n])
	copy(k.prf[:], o[n:])

	leaves := make([]node, 1<<profile)
	for j := range leaves {
		leaves[j] = h.wotsPk(seed, topLayer, 0, uint32(j))
	}
	topAdrs := func(z, i uint32) { h.setAdrs(topLayer, 0, adrsTree, 0, z, i) }
	k.kept = h.merkle(leaves, topAdrs)
	root := k.kept[profile][0]
	if top := Profile(layerHeights[topLayer]); profile < top {
		h.setAdrs(topLayer, 0, adrsSurrogate, 0, 0, 0)
		buf := make([]byte, int(top-profile)*n)
		h.secrets(seed, buf)
		for z := profile + 1; z <= top; z++ {
			s := node(buf[int(z-profile-1)*n:])
			k.surrogates = append(k.surrogates, s)
			topAdrs(uint32(z), 0)
			root = h.thPair(root[:], s[:])
		}
	}
	copy(k.pub[:n], o[:n])
	copy(k.pub[n:], root[:])
	return k, nil
}

// PublicKey returns the 36-byte public key P || root.
func (k *PrivateKey) PublicKey() []byte {
	return bytes.Clone(k.pub[:])
}

// Sign returns the signature of a 36-byte message. Signing is deterministic.
func (k *PrivateKey) Sign(msg []byte) ([]byte, error) {
	if len(msg) != MessageSize {
		return nil, errMessageSize
	}
	h := newHasher(k.pub[:n])
	seed := k.seed[:]

	// The randomizer: the first of R0, R0+1, R0+2, ... (mod 2^144) whose
	// index lands in the kept subtree, R0 from Keccak-256(prf || P || frame || m).
	var o [32]byte
	h.kh.Reset()
	h.kh.Write(k.prf[:])
	h.kh.Write(k.pub[:n])
	h.kh.Write(frame)
	h.kh.Write(msg)
	h.kh.Read(o[:]) //nolint:errcheck
	var (
		r       = node(o[:n])
		index   uint32
		indices [forsTrees]uint32
	)
	for i := uint64(0); ; i++ {
		if i > maxTries {
			return nil, errGrind
		}
		index, indices = h.digest(r[:], k.pub[:], msg)
		if _, leaf := position(index, topLayer); leaf < 1<<k.profile {
			break
		}
		// r++ as a big-endian integer, wrapping at 2^144.
		for j := n - 1; j >= 0; j-- {
			if r[j]++; r[j] != 0 {
				break
			}
		}
	}
	sig := make([]byte, 0, SignatureSize)
	sig = append(sig, r[:]...)
	tree, leaf := position(index, 0)
	sig, m := h.forsSign(sig, seed, tree, leaf, &indices)
	var err error
	for layer := range layers {
		tree, leaf := position(index, layer)
		if sig, err = h.wotsSign(sig, seed, byte(layer), tree, leaf, &m); err != nil {
			return nil, err
		}
		if layer == topLayer {
			sig = path(sig, k.kept, leaf)
			for _, s := range k.surrogates {
				sig = append(sig, s[:]...)
			}
			break
		}
		// A lower tree is rebuilt at every signature.
		leaves := make([]node, 1<<layerHeights[layer])
		for j := range leaves {
			leaves[j] = h.wotsPk(seed, byte(layer), tree, uint32(j))
		}
		levels := h.merkle(leaves, func(z, i uint32) { h.setAdrs(byte(layer), tree, adrsTree, 0, z, i) })
		sig = path(sig, levels, leaf)
		m = levels[layerHeights[layer]][0]
	}
	return sig, nil
}

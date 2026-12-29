package mip16index

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

const (
	fuseMagic      = "MIPF0001"
	FuseNumShards  = 256
)

func fuseMix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func fuseFingerprint(h uint64) byte {
	x := h ^ (h >> 32)
	return byte(x ^ (x >> 16) ^ (x >> 8))
}

func fastrange32(x, n uint32) uint32 {
	return uint32((uint64(x) * uint64(n)) >> 32)
}

func fuseSegLenFor(size int) uint32 {
	if size == 0 {
		return 4
	}
	f := math.Log(float64(size))/math.Log(3.33) + 2.25
	p := int(math.Floor(f))
	if p < 2 {
		p = 2
	} else if p > 18 {
		p = 18
	}
	return 1 << uint(p)
}

func fuseSizeFactor(size int) float64 {
	if size == 0 {
		return 1.125
	}
	l := math.Log(float64(size))
	if l < 1.0 {
		l = 1.0
	}
	f := 0.875 + 0.25*math.Log(1_000_000.0)/l
	if f < 1.125 {
		return 1.125
	}
	if f > 2.0 {
		return 2.0
	}
	return f
}

// Fuse8Shard is one of 256 independent 8-bit Binary Fuse filters (Graf & Lemire, ACM JEA 2022).
type Fuse8Shard struct {
	Seed        uint64
	SegLen      uint32
	SegLenMask  uint32
	SegCountLen uint32
	FP          []byte
}

func EmptyFuse8Shard() Fuse8Shard {
	return Fuse8Shard{SegLen: 1}
}

func (s *Fuse8Shard) MayContain(h uint64) bool {
	if len(s.FP) == 0 {
		return false
	}
	mh := fuseMix64(h + s.Seed)
	h0 := uint32(fastrange32(uint32(mh>>32), s.SegCountLen))
	h1 := (h0 + s.SegLen) ^ (uint32(mh>>18) & s.SegLenMask)
	h2 := (h0 + 2*s.SegLen) ^ (uint32(mh) & s.SegLenMask)
	return (s.FP[h0] ^ s.FP[h1] ^ s.FP[h2]) == fuseFingerprint(mh)
}

// BuildFuse8Shard builds an 8-bit Binary Fuse filter from unique 64-bit hashes.
func BuildFuse8Shard(keys []uint64, baseSeed uint64) Fuse8Shard {
	size := len(keys)
	if size == 0 {
		return EmptyFuse8Shard()
	}
	segLen := fuseSegLenFor(size)
	capLen := int(math.Ceil(float64(size) * fuseSizeFactor(size)))
	segCount := (capLen + int(segLen) - 1) / int(segLen)
	if segCount < 3 {
		segCount = 3
	}
	arrLen := segCount * int(segLen)
	if arrLen < size+32 {
		segCount++
		arrLen = segCount * int(segLen)
	}

	t2count := make([]byte, arrLen)
	t2hash := make([]uint64, arrLen)
	alone := make([]uint32, 0, arrLen)
	reverseOrder := make([]uint64, size)
	reverseH := make([]byte, size)

	for attempt := uint64(0); ; attempt++ {
		if attempt > 0 && attempt%16 == 0 {
			capLen = (capLen*11)/10 + int(segLen)
			if segLen < 4 {
				segLen = 4
			}
			segCount = (capLen + int(segLen) - 1) / int(segLen)
			if segCount < 3 {
				segCount = 3
			}
			arrLen = segCount * int(segLen)
			t2count = make([]byte, arrLen)
			t2hash = make([]uint64, arrLen)
		}
		seed := fuseMix64(baseSeed + attempt*DefaultSeed)
		segLenMask := segLen - 1
		segCountLen := uint32(segCount-2) * segLen
		clear(t2count)
		clear(t2hash)

		overflow := false
		for _, k := range keys {
			mh := fuseMix64(k + seed)
			h0 := fastrange32(uint32(mh>>32), segCountLen)
			h1 := (h0 + segLen) ^ (uint32(mh>>18) & segLenMask)
			h2 := (h0 + 2*segLen) ^ (uint32(mh) & segLenMask)
			if t2count[h0] == 255 || t2count[h1] == 255 || t2count[h2] == 255 {
				overflow = true
				break
			}
			t2count[h0]++
			t2hash[h0] ^= mh
			t2count[h1]++
			t2hash[h1] ^= mh
			t2count[h2]++
			t2hash[h2] ^= mh
		}
		if overflow {
			continue
		}

		alone = alone[:0]
		for i := 0; i < arrLen; i++ {
			if t2count[i] == 1 {
				alone = append(alone, uint32(i))
			}
		}

		stackSize := 0
		for len(alone) > 0 {
			i := alone[len(alone)-1]
			alone = alone[:len(alone)-1]
			if t2count[i] != 1 {
				continue
			}
			mh := t2hash[i]
			h0 := fastrange32(uint32(mh>>32), segCountLen)
			h1 := (h0 + segLen) ^ (uint32(mh>>18) & segLenMask)
			h2 := (h0 + 2*segLen) ^ (uint32(mh) & segLenMask)
			var found byte
			if i == h0 {
				found = 0
			} else if i == h1 {
				found = 1
			} else {
				found = 2
			}
			reverseOrder[stackSize] = mh
			reverseH[stackSize] = found
			stackSize++

			t2count[h0]--
			t2hash[h0] ^= mh
			if t2count[h0] == 1 {
				alone = append(alone, h0)
			}
			t2count[h1]--
			t2hash[h1] ^= mh
			if t2count[h1] == 1 {
				alone = append(alone, h1)
			}
			t2count[h2]--
			t2hash[h2] ^= mh
			if t2count[h2] == 1 {
				alone = append(alone, h2)
			}
		}

		if stackSize == size {
			fp := make([]byte, arrLen)
			for idx := stackSize - 1; idx >= 0; idx-- {
				mh := reverseOrder[idx]
				found := reverseH[idx]
				h0 := fastrange32(uint32(mh>>32), segCountLen)
				h1 := (h0 + segLen) ^ (uint32(mh>>18) & segLenMask)
				h2 := (h0 + 2*segLen) ^ (uint32(mh) & segLenMask)
				f := fuseFingerprint(mh)
				switch found {
				case 0:
					fp[h0] = f ^ fp[h1] ^ fp[h2]
				case 1:
					fp[h1] = f ^ fp[h0] ^ fp[h2]
				default:
					fp[h2] = f ^ fp[h0] ^ fp[h1]
				}
			}
			return Fuse8Shard{
				Seed:        seed,
				SegLen:      segLen,
				SegLenMask:  segLenMask,
				SegCountLen: segCountLen,
				FP:          fp,
			}
		}
	}
}

func (s *Fuse8Shard) WriteTo(w io.Writer) (int64, error) {
	var hdr [20]byte
	binary.LittleEndian.PutUint64(hdr[0:8], s.Seed)
	binary.LittleEndian.PutUint32(hdr[8:12], s.SegLen)
	binary.LittleEndian.PutUint32(hdr[12:16], s.SegCountLen)
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(len(s.FP)))
	n1, err := w.Write(hdr[:])
	if err != nil {
		return int64(n1), err
	}
	if len(s.FP) > 0 {
		n2, err := w.Write(s.FP)
		return int64(n1 + n2), err
	}
	return int64(n1), nil
}

// ShardedFuse8 holds 256 independent Binary Fuse8 shards indexed by h42 & 0xff.
type ShardedFuse8 struct {
	Shards [FuseNumShards]Fuse8Shard
}

func (sf *ShardedFuse8) MayContainHash(h uint64) bool {
	return sf.Shards[h&0xff].MayContain(h)
}

func WriteFuseHeader(w io.Writer) error {
	var hdr [16]byte
	copy(hdr[0:8], fuseMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], FuseNumShards)
	_, err := w.Write(hdr[:])
	return err
}

func ParseShardedFuse8(data []byte) (*ShardedFuse8, error) {
	if len(data) < 16 {
		return nil, errors.New("fuse8: file too short")
	}
	if string(data[0:8]) != fuseMagic {
		return nil, errors.New("fuse8: bad magic")
	}
	n := binary.LittleEndian.Uint32(data[8:12])
	if n != FuseNumShards {
		return nil, fmt.Errorf("fuse8: bad shard count %d", n)
	}
	sf := &ShardedFuse8{}
	pos := 16
	for i := 0; i < FuseNumShards; i++ {
		if pos+20 > len(data) {
			return nil, errors.New("fuse8: truncated shard header")
		}
		seed := binary.LittleEndian.Uint64(data[pos : pos+8])
		segLen := binary.LittleEndian.Uint32(data[pos+8 : pos+12])
		segCountLen := binary.LittleEndian.Uint32(data[pos+12 : pos+16])
		fpLen := int(binary.LittleEndian.Uint32(data[pos+16 : pos+20]))
		pos += 20
		if pos+fpLen > len(data) {
			return nil, errors.New("fuse8: truncated shard payload")
		}
		fp := make([]byte, fpLen)
		copy(fp, data[pos:pos+fpLen])
		pos += fpLen
		var mask uint32
		if segLen > 0 {
			mask = segLen - 1
		}
		sf.Shards[i] = Fuse8Shard{
			Seed:        seed,
			SegLen:      segLen,
			SegLenMask:  mask,
			SegCountLen: segCountLen,
			FP:          fp,
		}
	}
	return sf, nil
}

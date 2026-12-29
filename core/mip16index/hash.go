package mip16index

import (
	"encoding/binary"
	"hash/crc32"
	"math/bits"
)

const (
	DefaultSeed uint64 = 0x9e3779b97f4a7c15
	H42Mask     uint64 = (1 << 42) - 1

	// Key namespace tags — identical across all MIP-16 implementations (mip16d/Go/Rust/Java/C#).
	TagLogAddr     byte = 0x01
	TagLogT0       byte = 0x02
	TagLogT1       byte = 0x03
	TagLogT2       byte = 0x04
	TagLogT3       byte = 0x05
	TagLogAddrT0   byte = 0x06
	TagLogT0T1     byte = 0x07
	TagLogT0T2     byte = 0x08
	TagLogTopicAny byte = 0x09
	TagTxFrom      byte = 0x10
	TagTxTo        byte = 0x11
	TagTxToSel     byte = 0x12
	TagTxEthOut    byte = 0x13
	TagTxEthIn     byte = 0x14
	TagTraceFrom   byte = 0x20
	TagTraceTo     byte = 0x21
	TagTraceToSel  byte = 0x22
	TagEthOut      byte = 0x23
	TagEthIn       byte = 0x24
	TagIntEthOut   byte = 0x25
	TagIntEthIn    byte = 0x26
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func CRC32C(data []byte) uint32 {
	return crc32.Checksum(data, crc32cTable)
}

func CRC32CUpdate(crc uint32, data []byte) uint32 {
	return crc32.Update(crc, crc32cTable, data)
}

func gf2MatrixTimes(mat *[32]uint32, vec uint32) uint32 {
	var sum uint32
	for i := 0; vec != 0; i++ {
		if (vec & 1) != 0 {
			sum ^= mat[i]
		}
		vec >>= 1
	}
	return sum
}

func gf2MatrixSquare(dst, src *[32]uint32) {
	for i := 0; i < 32; i++ {
		dst[i] = gf2MatrixTimes(src, src[i])
	}
}

// CRC32CCombine computes CRC32C(a || b) from CRC32C(a), CRC32C(b), and len(b) in O(log len(b)).
func CRC32CCombine(crc1, crc2 uint32, len2 uint64) uint32 {
	if len2 == 0 {
		return crc1
	}
	var odd, even [32]uint32
	odd[0] = crc32.Castagnoli
	row := uint32(1)
	for i := 1; i < 32; i++ {
		odd[i] = row
		row <<= 1
	}
	gf2MatrixSquare(&even, &odd)
	gf2MatrixSquare(&odd, &even)
	for len2 != 0 {
		gf2MatrixSquare(&even, &odd)
		if (len2 & 1) != 0 {
			crc1 = gf2MatrixTimes(&even, crc1)
		}
		len2 >>= 1
		if len2 == 0 {
			break
		}
		gf2MatrixSquare(&odd, &even)
		if (len2 & 1) != 0 {
			crc1 = gf2MatrixTimes(&odd, crc1)
		}
		len2 >>= 1
	}
	return crc1 ^ crc2
}

const (
	wyS0 uint64 = 0xa0761d6478bd642f
	wyS1 uint64 = 0xe7037ed1a0b428db
	wyS2 uint64 = 0x8ebc6af09c88c6e3
	wyS3 uint64 = 0x589965cc75374cc3
)

func wymix(a, b uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	return lo ^ hi
}

func r4(p []byte) uint64 {
	return uint64(binary.LittleEndian.Uint32(p[:4]))
}

func r8(p []byte) uint64 {
	return binary.LittleEndian.Uint64(p[:8])
}

// Wyhash64 computes wyhash v4.
func Wyhash64(data []byte, seed uint64) uint64 {
	n := len(data)
	s := seed ^ wymix(seed^wyS0, wyS1)
	var a, b uint64
	if n <= 16 {
		if n >= 4 {
			a = (r4(data) << 32) | r4(data[(n>>3)<<2:])
			b = (r4(data[n-4:]) << 32) | r4(data[n-4-((n>>3)<<2):])
		} else if n > 0 {
			a = (uint64(data[0]) << 16) | (uint64(data[n>>1]) << 8) | uint64(data[n-1])
		}
	} else {
		i := n
		p := data
		if i > 48 {
			see1, see2 := s, s
			for i > 48 {
				s = wymix(r8(p)^wyS1, r8(p[8:])^s)
				see1 = wymix(r8(p[16:])^wyS2, r8(p[24:])^see1)
				see2 = wymix(r8(p[32:])^wyS3, r8(p[40:])^see2)
				p = p[48:]
				i -= 48
			}
			s ^= see1 ^ see2
		}
		for i > 16 {
			s = wymix(r8(p)^wyS1, r8(p[8:])^s)
			p = p[16:]
			i -= 16
		}
		a = r8(data[n-16:])
		b = r8(data[n-8:])
	}
	return wymix(wyS1^uint64(n), wymix(a^wyS1, b^s))
}

func Hash42(key []byte, seed uint64) uint64 {
	return Wyhash64(key, seed) & H42Mask
}

func HashTagAddr(tag byte, addr [20]byte) uint64 {
	var k [21]byte
	k[0] = tag
	copy(k[1:], addr[:])
	return Hash42(k[:], DefaultSeed)
}

func HashTagTopic(pos int, topic [32]byte) uint64 {
	var tag byte
	switch pos {
	case 0:
		tag = TagLogT0
	case 1:
		tag = TagLogT1
	case 2:
		tag = TagLogT2
	default:
		tag = TagLogT3
	}
	var k [33]byte
	k[0] = tag
	copy(k[1:], topic[:])
	return Hash42(k[:], DefaultSeed)
}

func HashTagAddrT0(addr [20]byte, topic0 [32]byte) uint64 {
	var k [53]byte
	k[0] = TagLogAddrT0
	copy(k[1:21], addr[:])
	copy(k[21:53], topic0[:])
	return Hash42(k[:], DefaultSeed)
}

func HashTagT0Ti(tag byte, topic0, topicI [32]byte) uint64 {
	var k [65]byte
	k[0] = tag
	copy(k[1:33], topic0[:])
	copy(k[33:65], topicI[:])
	return Hash42(k[:], DefaultSeed)
}

func HashTagTopicAny(topic [32]byte) uint64 {
	var k [33]byte
	k[0] = TagLogTopicAny
	copy(k[1:], topic[:])
	return Hash42(k[:], DefaultSeed)
}

func HashTagAddrSel(tag byte, addr [20]byte, sel [4]byte) uint64 {
	var k [25]byte
	k[0] = tag
	copy(k[1:21], addr[:])
	copy(k[21:25], sel[:])
	return Hash42(k[:], DefaultSeed)
}

// BuildTxClauses builds per-segment CNF clauses for eth_queryTransactions,
// automatically adapting to CDN snapshot flags (HistFlagNoTx / allTraced).
func BuildTxClauses(froms, tos [][20]byte, sels [][4]byte, flags uint32, allTraced bool) ([][]uint64, bool) {
	if len(froms) == 0 && len(tos) == 0 {
		return nil, false
	}
	var clauses [][]uint64
	if (flags & HistFlagNoTx) == 0 {
		if len(froms) > 0 {
			cl := make([]uint64, len(froms))
			for i, a := range froms {
				cl[i] = HashTagAddr(TagTxFrom, a)
			}
			clauses = append(clauses, cl)
		}
		if len(tos) > 0 && len(sels) > 0 && len(tos)*len(sels) <= 32 {
			cl := make([]uint64, 0, len(tos)*len(sels))
			for _, a := range tos {
				for _, s := range sels {
					cl = append(cl, HashTagAddrSel(TagTxToSel, a, s))
				}
			}
			clauses = append(clauses, cl)
		} else if len(tos) > 0 {
			cl := make([]uint64, len(tos))
			for i, a := range tos {
				cl[i] = HashTagAddr(TagTxTo, a)
			}
			clauses = append(clauses, cl)
		}
		return clauses, len(clauses) > 0
	}
	if !allTraced {
		return nil, false
	}
	if len(froms) > 0 {
		cl := make([]uint64, len(froms))
		for i, a := range froms {
			cl[i] = HashTagAddr(TagTraceFrom, a)
		}
		clauses = append(clauses, cl)
	}
	if len(tos) > 0 {
		cl := make([]uint64, len(tos))
		for i, a := range tos {
			cl[i] = HashTagAddr(TagTraceTo, a)
		}
		clauses = append(clauses, cl)
	}
	return clauses, len(clauses) > 0
}

// BuildLogClauses builds per-segment CNF clauses for eth_queryLogs,
// using atomic TagLogTopicAny on CDN segments (HistFlagUntypedTopics).
func BuildLogClauses(addrs [][20]byte, topics [][][32]byte, flags uint32) ([][]uint64, bool) {
	var clauses [][]uint64
	if (flags & HistFlagUntypedTopics) != 0 {
		if len(addrs) > 0 {
			cl := make([]uint64, len(addrs))
			for i, a := range addrs {
				cl[i] = HashTagAddr(TagLogAddr, a)
			}
			clauses = append(clauses, cl)
		}
		for _, alts := range topics {
			if len(alts) == 0 {
				continue
			}
			cl := make([]uint64, len(alts))
			for i, t := range alts {
				cl[i] = HashTagTopicAny(t)
			}
			clauses = append(clauses, cl)
		}
		return clauses, len(clauses) > 0
	}
	hasT0 := len(topics) > 0 && len(topics[0]) > 0
	if len(addrs) > 0 && hasT0 && len(addrs)*len(topics[0]) <= 32 {
		cl := make([]uint64, 0, len(addrs)*len(topics[0]))
		for _, a := range addrs {
			for _, t0 := range topics[0] {
				cl = append(cl, HashTagAddrT0(a, t0))
			}
		}
		clauses = append(clauses, cl)
	} else {
		if len(addrs) > 0 {
			cl := make([]uint64, len(addrs))
			for i, a := range addrs {
				cl[i] = HashTagAddr(TagLogAddr, a)
			}
			clauses = append(clauses, cl)
		}
		if hasT0 {
			cl := make([]uint64, len(topics[0]))
			for i, t0 := range topics[0] {
				cl[i] = HashTagTopic(0, t0)
			}
			clauses = append(clauses, cl)
		}
	}
	for pos := 1; pos < len(topics) && pos < 4; pos++ {
		if len(topics[pos]) == 0 {
			continue
		}
		if hasT0 && (pos == 1 || pos == 2) && len(topics[0])*len(topics[pos]) <= 32 {
			tag := byte(TagLogT0T1)
			if pos == 2 {
				tag = TagLogT0T2
			}
			cl := make([]uint64, 0, len(topics[0])*len(topics[pos]))
			for _, t0 := range topics[0] {
				for _, ti := range topics[pos] {
					cl = append(cl, HashTagT0Ti(tag, t0, ti))
				}
			}
			clauses = append(clauses, cl)
		} else {
			cl := make([]uint64, len(topics[pos]))
			for i, ti := range topics[pos] {
				cl[i] = HashTagTopic(pos, ti)
			}
			clauses = append(clauses, cl)
		}
	}
	return clauses, len(clauses) > 0
}

// BuildFrameClauses builds per-segment CNF clauses for eth_queryTraces and eth_queryTransfers,
// matching mip16d's TagTraceFrom/TagTraceTo keys across both CDN and live-synced segments.
func BuildFrameClauses(froms, tos [][20]byte, sels [][4]byte, transfersOnly bool, flags uint32) ([][]uint64, bool) {
	_, _, _ = sels, transfersOnly, flags
	var clauses [][]uint64
	if len(froms) > 0 {
		cl := make([]uint64, len(froms))
		for i, a := range froms {
			cl[i] = HashTagAddr(TagTraceFrom, a)
		}
		clauses = append(clauses, cl)
	}
	if len(tos) > 0 {
		cl := make([]uint64, len(tos))
		for i, a := range tos {
			cl[i] = HashTagAddr(TagTraceTo, a)
		}
		clauses = append(clauses, cl)
	}
	return clauses, len(clauses) > 0
}

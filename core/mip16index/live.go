package mip16index

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

const (
	walMagic       = "LVWL0003"
	walHeaderLen   = 16  // [magic:8][baseBlock:u64 LE]
	walTagBlock    = byte(1)
	walFlagTraced  = byte(1)
	walBlockHdrLen = 112 // [tag:1][flags:1][pad:2][blockNum:8][txCount:4][nPost:4][hash:32][parentHash:32][miner:20][timestamp:8]

	MaxBlockTxs uint32 = (1 << 22) - 1
	txIdxBits   uint   = 22
	txIdxMask   uint64 = (1 << txIdxBits) - 1
)

// Posting pairs a 42-bit key hash with a tx index within a single block.
type Posting struct {
	H42   uint64
	TxIdx uint32
}

// BlockEvent is one block's worth of postings + canonical identity/trace coverage committed atomically.
type BlockEvent struct {
	BlockNum   uint64
	BlockHash  [32]byte
	ParentHash [32]byte
	Miner      [20]byte
	Timestamp  uint64
	Traced     bool
	TxCount    uint32
	Postings   []Posting
}

// TipBlock is the deduplicated, sorted in-memory representation of an unsealed block.
type TipBlock struct {
	Ref       BlockRef
	TxCount   uint32
	HasTraces bool
	Postings  []uint64 // sorted unique ((txIdx << 42) | (h42 & H42Mask))
}

func tipBlockFromEvent(ev BlockEvent) (*TipBlock, error) {
	if ev.TxCount > MaxBlockTxs {
		return nil, fmt.Errorf("mip16index: block %d txCount %d exceeds 22-bit limit", ev.BlockNum, ev.TxCount)
	}
	packed := make([]uint64, 0, len(ev.Postings))
	for _, p := range ev.Postings {
		if p.TxIdx >= ev.TxCount {
			return nil, fmt.Errorf("mip16index: block %d posting txIdx %d >= txCount %d", ev.BlockNum, p.TxIdx, ev.TxCount)
		}
		packed = append(packed, (uint64(p.TxIdx)<<42)|(p.H42&H42Mask))
	}
	slices.Sort(packed)
	packed = slices.Compact(packed)
	return &TipBlock{
		Ref: BlockRef{
			Number:     ev.BlockNum,
			Hash:       ev.BlockHash,
			ParentHash: ev.ParentHash,
			Miner:      ev.Miner,
			Timestamp:  ev.Timestamp,
		},
		TxCount:   ev.TxCount,
		HasTraces: ev.Traced,
		Postings:  packed,
	}, nil
}

// failPointHook is nil in production; tests set it to inject I/O failures at named filesystem steps.
var failPointHook func(op string) error

func checkFailPoint(op string) error {
	if failPointHook != nil {
		return failPointHook(op)
	}
	return nil
}

func liveLogPath(dir string, id uint64) string {
	return filepath.Join(dir, fmt.Sprintf("live.%06d.log", id))
}

func encodeLiveRecord(blk *TipBlock, out []byte) ([]byte, error) {
	if blk.TxCount > MaxBlockTxs {
		return nil, fmt.Errorf("mip16index: block %d txCount %d exceeds 22-bit limit", blk.Ref.Number, blk.TxCount)
	}
	recStart := len(out)
	var hdr [walBlockHdrLen]byte
	hdr[0] = walTagBlock
	if blk.HasTraces {
		hdr[1] = walFlagTraced
	}
	binary.LittleEndian.PutUint64(hdr[4:12], blk.Ref.Number)
	binary.LittleEndian.PutUint32(hdr[12:16], blk.TxCount)
	binary.LittleEndian.PutUint32(hdr[16:20], uint32(len(blk.Postings)))
	copy(hdr[20:52], blk.Ref.Hash[:])
	copy(hdr[52:84], blk.Ref.ParentHash[:])
	copy(hdr[84:104], blk.Ref.Miner[:])
	binary.LittleEndian.PutUint64(hdr[104:112], blk.Ref.Timestamp)
	out = append(out, hdr[:]...)
	var u8 [8]byte
	for _, p := range blk.Postings {
		binary.LittleEndian.PutUint64(u8[:], p)
		out = append(out, u8[:]...)
	}
	crc := CRC32C(out[recStart:])
	var u4 [4]byte
	binary.LittleEndian.PutUint32(u4[:], crc)
	out = append(out, u4[:]...)
	return out, nil
}

// LiveRam is the pure-RAM inverted index backed by an append-only live.<id>.log (LVWL0003).
type LiveRam struct {
	blocks   []*TipBlock
	endOffs  []int64
	inv      map[uint64][]uint64 // h42 -> sorted unique ((blockNum << 22) | txIdx)
	untraced []uint64            // sorted untraced block numbers
}

func newLiveRam() *LiveRam {
	return &LiveRam{inv: make(map[uint64][]uint64)}
}

func (l *LiveRam) isEmpty() bool { return len(l.blocks) == 0 }
func (l *LiveRam) len() int      { return len(l.blocks) }

func (l *LiveRam) loBlock() (uint64, bool) {
	if len(l.blocks) == 0 {
		return 0, false
	}
	return l.blocks[0].Ref.Number, true
}

func (l *LiveRam) hiBlock() (uint64, bool) {
	if len(l.blocks) == 0 {
		return 0, false
	}
	return l.blocks[len(l.blocks)-1].Ref.Number, true
}

func (l *LiveRam) getBlock(num uint64) (*TipBlock, bool) {
	lo, ok := l.loBlock()
	if !ok || num < lo {
		return nil, false
	}
	idx := int(num - lo)
	if idx >= len(l.blocks) {
		return nil, false
	}
	return l.blocks[idx], true
}

func (l *LiveRam) pushRam(blk *TipBlock, endOff int64) {
	bnum := blk.Ref.Number
	for _, p := range blk.Postings {
		txIdx := p >> 42
		h42 := p & H42Mask
		entry := (bnum << txIdxBits) | (txIdx & txIdxMask)
		v := l.inv[h42]
		if len(v) == 0 || v[len(v)-1] != entry {
			l.inv[h42] = append(v, entry)
		}
	}
	if !blk.HasTraces {
		l.untraced = append(l.untraced, bnum)
	}
	l.blocks = append(l.blocks, blk)
	l.endOffs = append(l.endOffs, endOff)
}

func (l *LiveRam) allTracedIn(lo, hi uint64) bool {
	if len(l.untraced) == 0 || lo > hi {
		return true
	}
	idx := sort.Search(len(l.untraced), func(i int) bool { return l.untraced[i] >= lo })
	return idx >= len(l.untraced) || l.untraced[idx] > hi
}

func (l *LiveRam) rollbackRam(keepBlock uint64) int {
	popped := 0
	for len(l.blocks) > 0 {
		back := l.blocks[len(l.blocks)-1]
		if back.Ref.Number <= keepBlock {
			break
		}
		l.blocks = l.blocks[:len(l.blocks)-1]
		l.endOffs = l.endOffs[:len(l.endOffs)-1]
		if !back.HasTraces && len(l.untraced) > 0 && l.untraced[len(l.untraced)-1] == back.Ref.Number {
			l.untraced = l.untraced[:len(l.untraced)-1]
		}
		bnum := back.Ref.Number
		for _, p := range back.Postings {
			h42 := p & H42Mask
			v := l.inv[h42]
			for len(v) > 0 && (v[len(v)-1]>>txIdxBits) >= bnum {
				v = v[:len(v)-1]
			}
			if len(v) == 0 {
				delete(l.inv, h42)
			} else {
				l.inv[h42] = v
			}
		}
		popped++
	}
	return popped
}

func (l *LiveRam) popFrontN(n int, newEndOffs []int64) {
	if n >= len(l.blocks) {
		l.clear()
		return
	}
	cutBlk := l.blocks[n].Ref.Number
	for i := 0; i < n; i++ {
		for _, p := range l.blocks[i].Postings {
			h42 := p & H42Mask
			v, ok := l.inv[h42]
			if !ok {
				continue
			}
			drop := sort.Search(len(v), func(j int) bool { return (v[j] >> txIdxBits) >= cutBlk })
			if drop >= len(v) {
				delete(l.inv, h42)
			} else if drop > 0 {
				l.inv[h42] = append([]uint64(nil), v[drop:]...)
			}
		}
	}
	l.blocks = append([]*TipBlock(nil), l.blocks[n:]...)
	l.endOffs = newEndOffs
	uDrop := sort.Search(len(l.untraced), func(i int) bool { return l.untraced[i] >= cutBlk })
	if uDrop > 0 {
		l.untraced = append([]uint64(nil), l.untraced[uDrop:]...)
	}
}

func (l *LiveRam) clear() {
	l.blocks = nil
	l.endOffs = nil
	clear(l.inv)
	l.untraced = nil
}

type liveSliceIter struct {
	slice []uint64
	pos   int
	end   int
	desc  bool
}

func newLiveSliceIter(v []uint64, loKey, hiKey uint64, desc bool) *liveSliceIter {
	if len(v) == 0 || v[len(v)-1] < loKey || v[0] > hiKey {
		return nil
	}
	pos := sort.Search(len(v), func(i int) bool { return v[i] >= loKey })
	end := sort.Search(len(v), func(i int) bool { return v[i] > hiKey })
	if pos >= end {
		return nil
	}
	return &liveSliceIter{slice: v, pos: pos, end: end, desc: desc}
}

func (it *liveSliceIter) curr() (uint64, bool) {
	if it.pos >= it.end {
		return 0, false
	}
	if it.desc {
		return it.slice[it.end-1], true
	}
	return it.slice[it.pos], true
}

func (it *liveSliceIter) advance() (uint64, bool) {
	if it.pos >= it.end {
		return 0, false
	}
	if it.desc {
		it.end--
	} else {
		it.pos++
	}
	return it.curr()
}

func (it *liveSliceIter) seek(target uint64) (uint64, bool) {
	cur, ok := it.curr()
	if !ok {
		return 0, false
	}
	if !it.desc {
		if cur >= target {
			return cur, true
		}
		it.pos = gallopFirstFalse(it.pos+1, it.end, func(m int) bool { return it.slice[m] < target })
	} else {
		if cur <= target {
			return cur, true
		}
		idx, found := gallopLastFalse(it.pos, it.end, func(m int) bool { return it.slice[m] > target })
		if found {
			it.end = idx + 1
		} else {
			it.end = it.pos
		}
	}
	return it.curr()
}

func (it *liveSliceIter) batchSpan() (uint32, uint32, int, int, bool) { return 0, 0, 0, 0, false }
func (it *liveSliceIter) prefetchSpan(uint32, uint32, int) bool       { return true }

func (l *LiveRam) queryClauseTxsBatch(clauses [][]uint64, loBlk, hiBlk uint64, desc bool, batch *blockBatchState) {
	if len(clauses) == 0 || loBlk > hiBlk || len(l.inv) == 0 || batch.stopped {
		return
	}
	loKey := loBlk << txIdxBits
	hiKey := (hiBlk << txIdxBits) | txIdxMask
	type scoredOr struct {
		est int
		oc  *orCursor[uint64]
	}
	scored := make([]scoredOr, 0, len(clauses))
	for _, cl := range clauses {
		iters := make([]seekCursor[uint64], 0, len(cl))
		est := 0
		for _, h := range cl {
			if v, ok := l.inv[h&H42Mask]; ok {
				if it := newLiveSliceIter(v, loKey, hiKey, desc); it != nil {
					est += it.end - it.pos
					iters = append(iters, it)
				}
			}
		}
		oc := newOrCursor(iters, desc)
		if oc == nil {
			return
		}
		scored = append(scored, scoredOr{est: est, oc: oc})
	}
	if len(scored) > 1 {
		slices.SortFunc(scored, func(a, b scoredOr) int { return a.est - b.est })
	}
	ors := make([]*orCursor[uint64], len(scored))
	for i, s := range scored {
		ors[i] = s.oc
	}
	cur := newAndCursor(ors, false)
	for {
		v, ok := cur.next()
		if !ok {
			return
		}
		if !batch.push(BlockTx{BlockNum: v >> txIdxBits, TxIndex: uint32(v & txIdxMask)}) {
			return
		}
	}
}

// openAndReplayLiveLog replays LVWL0003 into RAM without ever truncating in place.
func openAndReplayLiveLog(path string, expectFirst uint64, prevHash [32]byte, hasPrevHash, writable bool) (*LiveRam, *os.File, int64, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, 0, false, err
	}
	if len(raw) < walHeaderLen || string(raw[0:8]) != walMagic {
		return nil, nil, 0, false, fmt.Errorf("%s: bad LVWL0003 header", path)
	}
	fileFirst := binary.LittleEndian.Uint64(raw[8:16])
	if fileFirst != expectFirst {
		return nil, nil, 0, false, fmt.Errorf("%s: live log first_block %d != expected %d", path, fileFirst, expectFirst)
	}
	ram := newLiveRam()
	pos := walHeaderLen
	expectBlk := expectFirst
	for pos+walBlockHdrLen+4 <= len(raw) && raw[pos] == walTagBlock {
		flags := raw[pos+1]
		bnum := binary.LittleEndian.Uint64(raw[pos+4 : pos+12])
		txCount := binary.LittleEndian.Uint32(raw[pos+12 : pos+16])
		if txCount > MaxBlockTxs {
			break
		}
		nPost := int(binary.LittleEndian.Uint32(raw[pos+16 : pos+20]))
		recLen := walBlockHdrLen + nPost*8 + 4
		if nPost < 0 || recLen < walBlockHdrLen+4 || pos+recLen > len(raw) {
			break
		}
		if CRC32C(raw[pos:pos+recLen-4]) != binary.LittleEndian.Uint32(raw[pos+recLen-4:pos+recLen]) {
			break // torn/corrupt tail record
		}
		var hash, parentHash [32]byte
		var miner [20]byte
		copy(hash[:], raw[pos+20:pos+52])
		copy(parentHash[:], raw[pos+52:pos+84])
		copy(miner[:], raw[pos+84:pos+104])
		timestamp := binary.LittleEndian.Uint64(raw[pos+104 : pos+112])
		if bnum != expectBlk || (hasPrevHash && parentHash != prevHash) {
			return nil, nil, 0, false, fmt.Errorf("%s: chain mismatch at block %d (expected %d)", path, bnum, expectBlk)
		}
		pOff := pos + walBlockHdrLen
		postings := make([]uint64, nPost)
		sorted := true
		for i := 0; i < nPost; i++ {
			v := binary.LittleEndian.Uint64(raw[pOff+i*8 : pOff+i*8+8])
			if i > 0 && v <= postings[i-1] {
				sorted = false
			}
			postings[i] = v
		}
		if !sorted {
			slices.Sort(postings)
			postings = slices.Compact(postings)
		}
		pos += recLen
		prevHash = hash
		hasPrevHash = true
		expectBlk++
		ram.pushRam(&TipBlock{
			Ref: BlockRef{
				Number:     bnum,
				Hash:       hash,
				ParentHash: parentHash,
				Miner:      miner,
				Timestamp:  timestamp,
			},
			TxCount:   txCount,
			HasTraces: (flags & walFlagTraced) != 0,
			Postings:  postings,
		}, int64(pos))
	}
	torn := pos < len(raw)
	var f *os.File
	if writable {
		f, err = os.OpenFile(path, os.O_RDWR, 0o644)
		if err != nil {
			return nil, nil, 0, false, err
		}
		if _, err := f.Seek(int64(pos), io.SeekStart); err != nil {
			f.Close()
			return nil, nil, 0, false, err
		}
	}
	return ram, f, int64(pos), torn, nil
}

func writeNewLiveLog(dir string, id, firstBlock uint64, blocks []*TipBlock, failpoint string) (*os.File, int64, []int64, error) {
	if err := checkFailPoint(failpoint); err != nil {
		return nil, 0, nil, err
	}
	path := liveLogPath(dir, id)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
	if err != nil {
		return nil, 0, nil, err
	}
	buf := make([]byte, 0, 64*1024)
	buf = append(buf, walMagic...)
	var u8 [8]byte
	binary.LittleEndian.PutUint64(u8[:], firstBlock)
	buf = append(buf, u8[:]...)
	endOffs := make([]int64, 0, len(blocks))
	for _, blk := range blocks {
		var e error
		buf, e = encodeLiveRecord(blk, buf)
		if e != nil {
			f.Close()
			_ = os.Remove(path)
			return nil, 0, nil, e
		}
		endOffs = append(endOffs, int64(len(buf)))
	}
	if _, err := f.Write(buf); err != nil {
		f.Close()
		_ = os.Remove(path)
		return nil, 0, nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(path)
		return nil, 0, nil, err
	}
	if err := syncDir(dir); err != nil {
		f.Close()
		_ = os.Remove(path)
		return nil, 0, nil, err
	}
	return f, int64(len(buf)), endOffs, nil
}

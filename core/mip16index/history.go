package mip16index

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const (
	histMagic      = "HIST0003"
	blkMagic       = "MIPB0001"
	footerMagic    = "HEND"
	histHdrLen     = 112
	blkHdrLen      = 32
	brefRecLen     = 92
	outerBuckets   = FuseNumShards // 256
	innerBuckets   = 1024
	numBuckets     = outerBuckets * innerBuckets // 262,144
	val40Mask      = (uint64(1) << 40) - 1
	off39Mask      = (uint64(1) << 39) - 1
	arenaBit       = uint64(1) << 39
	chunkedBit     = uint32(1) << 31
	cntMask        = ^chunkedBit
	chunkBitmapBit = uint32(1) << 31
	chunkU16Bit    = uint32(1) << 30
	chunkLazyMask  = chunkBitmapBit | chunkU16Bit
	chunkCntMask   = ^chunkLazyMask
	bitmapMaxSpan  = uint32(2048)
	SubblockLen    = 128

	HistFlagUntypedTopics uint32 = 1 << 0
	HistFlagNoTx          uint32 = 1 << 1
	HistFlagHasBlk        uint32 = 1 << 2
	histKnownFlags               = HistFlagUntypedTopics | HistFlagNoTx | HistFlagHasBlk
)

func bucketOf(h42 uint64) int {
	return int(((h42 & 0xff) << 10) | ((h42 >> 8) & 0x3ff))
}

func h42Of(b int, hsuf uint64) uint64 {
	return (hsuf << 18) | (uint64(b&0x3ff) << 8) | uint64(b>>10)
}

func segName(id uint64) string {
	return fmt.Sprintf("seg.%06d", id)
}

type BlockRef struct {
	Number     uint64
	Hash       [32]byte
	ParentHash [32]byte
	Miner      [20]byte
	Timestamp  uint64
}

type crcWriter struct {
	f   *os.File
	bw  *bufio.Writer
	crc uint32
}

func newCRCWriter(path string, capBytes int) (*crcWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &crcWriter{f: f, bw: bufio.NewWriterSize(f, capBytes)}, nil
}

func (w *crcWriter) Write(p []byte) (int, error) {
	w.crc = CRC32CUpdate(w.crc, p)
	return w.bw.Write(p)
}

func (w *crcWriter) writeAll(p []byte) error {
	_, err := w.Write(p)
	return err
}

func (w *crcWriter) writeU32(v uint32) error {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return w.writeAll(b[:])
}

func (w *crcWriter) writeU64(v uint64) error {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return w.writeAll(b[:])
}

func (w *crcWriter) closeAbort() {
	if w != nil && w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

func (w *crcWriter) finish() error {
	var foot [8]byte
	binary.LittleEndian.PutUint32(foot[0:4], w.crc)
	copy(foot[4:8], footerMagic)
	if _, err := w.bw.Write(foot[:]); err != nil {
		w.closeAbort()
		return err
	}
	if err := w.bw.Flush(); err != nil {
		w.closeAbort()
		return err
	}
	if err := w.f.Sync(); err != nil {
		w.closeAbort()
		return err
	}
	f := w.f
	w.f = nil
	return f.Close()
}

type dirWriter struct {
	f             *os.File
	bw            *bufio.Writer
	txCumOff      uint64
	tracedBitsOff uint64
	bucketsOff    uint64
	slotsOff      uint64
	slotCount     uint64
	slotsCRC      uint32
}

func newDirWriter(path string, txCumLen, tracedBitsLen int) (*dirWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	txCumOff := uint64(histHdrLen)
	tracedBitsOff := txCumOff + uint64(txCumLen*4)
	bucketsOff := tracedBitsOff + uint64(tracedBitsLen)
	slotsOff := bucketsOff + uint64((numBuckets+1)*8)
	if _, err := f.Seek(int64(slotsOff), io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return &dirWriter{
		f:             f,
		bw:            bufio.NewWriterSize(f, 1<<20),
		txCumOff:      txCumOff,
		tracedBitsOff: tracedBitsOff,
		bucketsOff:    bucketsOff,
		slotsOff:      slotsOff,
	}, nil
}

func (w *dirWriter) pushSlot(slot uint64) error {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], slot)
	w.slotsCRC = CRC32CUpdate(w.slotsCRC, b[:])
	w.slotCount++
	_, err := w.bw.Write(b[:])
	return err
}

func (w *dirWriter) closeAbort() {
	if w != nil && w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

func (w *dirWriter) finish(loBlock, hiBlock uint64, flags uint32, hiHash [32]byte, txCum []uint32, tracedBits []byte, buckets []uint64) error {
	if err := w.bw.Flush(); err != nil {
		w.closeAbort()
		return err
	}
	prefix := make([]byte, 0, w.slotsOff)
	var hdr [histHdrLen]byte
	copy(hdr[0:8], histMagic)
	binary.LittleEndian.PutUint64(hdr[8:16], loBlock)
	binary.LittleEndian.PutUint64(hdr[16:24], hiBlock)
	binary.LittleEndian.PutUint32(hdr[24:28], txCum[len(txCum)-1])
	binary.LittleEndian.PutUint32(hdr[28:32], flags)
	binary.LittleEndian.PutUint64(hdr[32:40], w.slotCount)
	binary.LittleEndian.PutUint64(hdr[40:48], w.txCumOff)
	binary.LittleEndian.PutUint64(hdr[48:56], w.bucketsOff)
	binary.LittleEndian.PutUint64(hdr[56:64], w.slotsOff)
	copy(hdr[64:96], hiHash[:])
	binary.LittleEndian.PutUint64(hdr[96:104], w.tracedBitsOff)
	binary.LittleEndian.PutUint64(hdr[104:112], uint64(len(tracedBits)))
	prefix = append(prefix, hdr[:]...)
	var u4 [4]byte
	for _, c := range txCum {
		binary.LittleEndian.PutUint32(u4[:], c)
		prefix = append(prefix, u4[:]...)
	}
	prefix = append(prefix, tracedBits...)
	var u8 [8]byte
	for _, b := range buckets {
		binary.LittleEndian.PutUint64(u8[:], b)
		prefix = append(prefix, u8[:]...)
	}
	totalCRC := CRC32CCombine(CRC32C(prefix), w.slotsCRC, w.slotCount*8)
	if _, err := w.f.Seek(0, io.SeekStart); err != nil {
		w.closeAbort()
		return err
	}
	if _, err := w.f.Write(prefix); err != nil {
		w.closeAbort()
		return err
	}
	if _, err := w.f.Seek(int64(w.slotsOff+w.slotCount*8), io.SeekStart); err != nil {
		w.closeAbort()
		return err
	}
	var foot [8]byte
	binary.LittleEndian.PutUint32(foot[0:4], totalCRC)
	copy(foot[4:8], footerMagic)
	if _, err := w.f.Write(foot[:]); err != nil {
		w.closeAbort()
		return err
	}
	if err := w.f.Sync(); err != nil {
		w.closeAbort()
		return err
	}
	f := w.f
	w.f = nil
	return f.Close()
}

type fusePendingShard struct {
	outer int
	keys  []uint64
}

type streamingFuseWriter struct {
	fw      *crcWriter
	pending []fusePendingShard
}

func newStreamingFuseWriter(path string) (*streamingFuseWriter, error) {
	fw, err := newCRCWriter(path, 256*1024)
	if err != nil {
		return nil, err
	}
	var hdr [16]byte
	copy(hdr[0:8], fuseMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], FuseNumShards)
	if err := fw.writeAll(hdr[:]); err != nil {
		fw.closeAbort()
		return nil, err
	}
	return &streamingFuseWriter{fw: fw, pending: make([]fusePendingShard, 0, 4)}, nil
}

func (s *streamingFuseWriter) pushShard(outer int, keys []uint64) error {
	s.pending = append(s.pending, fusePendingShard{outer: outer, keys: keys})
	if len(s.pending) >= 4 {
		return s.flushBatch()
	}
	return nil
}

func (s *streamingFuseWriter) flushBatch() error {
	if len(s.pending) == 0 {
		return nil
	}
	batch := s.pending
	s.pending = make([]fusePendingShard, 0, 4)
	bufs := make([][]byte, len(batch))
	if len(batch) == 1 {
		var bb bytes.Buffer
		sh := BuildFuse8Shard(batch[0].keys, uint64(batch[0].outer)+1)
		_, _ = sh.WriteTo(&bb)
		bufs[0] = bb.Bytes()
	} else {
		var wg sync.WaitGroup
		wg.Add(len(batch))
		for idx, item := range batch {
			go func(i int, it fusePendingShard) {
				defer wg.Done()
				var bb bytes.Buffer
				sh := BuildFuse8Shard(it.keys, uint64(it.outer)+1)
				_, _ = sh.WriteTo(&bb)
				bufs[i] = bb.Bytes()
			}(idx, item)
		}
		wg.Wait()
	}
	for _, b := range bufs {
		if err := s.fw.writeAll(b); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamingFuseWriter) closeAbort() {
	if s != nil {
		s.fw.closeAbort()
	}
}

func (s *streamingFuseWriter) finish() error {
	if err := s.flushBatch(); err != nil {
		s.closeAbort()
		return err
	}
	return s.fw.finish()
}

func verifyFooterCRC(data []byte, label string) error {
	if len(data) < 8 || string(data[len(data)-4:]) != footerMagic {
		return fmt.Errorf("%s: missing HEND integrity footer", label)
	}
	expect := binary.LittleEndian.Uint32(data[len(data)-8 : len(data)-4])
	actual := CRC32C(data[:len(data)-8])
	if actual != expect {
		return fmt.Errorf("%s: CRC32C mismatch (expected 0x%08x, got 0x%08x)", label, expect, actual)
	}
	return nil
}

func verifyFileCRC(path, label string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	sz := st.Size()
	if sz < 8 {
		return fmt.Errorf("%s: truncated file (<8 bytes)", label)
	}
	buf := make([]byte, 256*1024)
	rem := sz - 8
	var crc uint32
	for rem > 0 {
		want := int64(len(buf))
		if rem < want {
			want = rem
		}
		n, rerr := io.ReadFull(f, buf[:want])
		if rerr != nil {
			return rerr
		}
		crc = CRC32CUpdate(crc, buf[:n])
		rem -= int64(n)
	}
	var foot [8]byte
	if _, err := io.ReadFull(f, foot[:]); err != nil {
		return err
	}
	if string(foot[4:8]) != footerMagic {
		return fmt.Errorf("%s: missing HEND footer", label)
	}
	expect := binary.LittleEndian.Uint32(foot[0:4])
	if crc != expect {
		return fmt.Errorf("%s: CRC32C mismatch (expected 0x%08x, got 0x%08x)", label, expect, crc)
	}
	_ = dropFileCache(path)
	return nil
}

func verifyTailCRC(data []byte, prefixCRC uint32, from int, label string) error {
	if len(data) < 8 || string(data[len(data)-4:]) != footerMagic {
		return fmt.Errorf("%s: missing HEND footer", label)
	}
	bodyEnd := len(data) - 8
	if from > bodyEnd {
		return fmt.Errorf("%s: corrupt tail offset", label)
	}
	actual := CRC32CUpdate(prefixCRC, data[from:bodyEnd])
	expect := binary.LittleEndian.Uint32(data[bodyEnd : bodyEnd+4])
	if actual != expect {
		return fmt.Errorf("%s: CRC32C mismatch during merge (expected 0x%08x, got 0x%08x)", label, expect, actual)
	}
	return nil
}

// --- Varint & 3-way Chunk Codec ---

func putVarint(v uint32, out []byte) []byte {
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func getVarint(src []byte, pos int) (uint32, int) {
	if pos >= len(src) {
		return 0, pos
	}
	b0 := src[pos]
	if b0 < 0x80 {
		return uint32(b0), pos + 1
	}
	if pos+1 >= len(src) {
		return uint32(b0 & 0x7f), pos + 1
	}
	b1 := src[pos+1]
	if b1 < 0x80 {
		return uint32(b0&0x7f) | (uint32(b1) << 7), pos + 2
	}
	var v uint32
	var shift uint
	for pos < len(src) && shift < 35 {
		b := src[pos]
		pos++
		v |= uint32(b&0x7f) << shift
		if b < 0x80 {
			break
		}
		shift += 7
	}
	return v, pos
}

func flatFirstLast(cnt uint32, src []byte) (uint32, uint32) {
	if cnt == 0 {
		return 0, 0
	}
	first, pos := getVarint(src, 0)
	prev := first
	for i := uint32(1); i < cnt; i++ {
		var d uint32
		d, pos = getVarint(src, pos)
		prev += d
	}
	return first, prev
}

func decodeDVArray(cnt int, src []byte, out *[SubblockLen]uint32) {
	pos := 0
	var prev uint32
	for i := 0; i < cnt; i++ {
		var d uint32
		d, pos = getVarint(src, pos)
		prev += d
		out[i] = prev
	}
}

func decodeDVChunk(cnt int, firstTx uint32, src []byte, out *[SubblockLen]uint32) {
	if cnt == 0 {
		return
	}
	out[0] = firstTx
	pos := 0
	prev := firstTx
	for i := 1; i < cnt; i++ {
		var d uint32
		d, pos = getVarint(src, pos)
		prev += d
		out[i] = prev
	}
}

type chunkHdr struct {
	count   uint32
	firstTx uint32
	lastTx  uint32
	endOff  uint32
}

func readChunkHdr(hdrs []byte, idx int) chunkHdr {
	o := idx * 16
	return chunkHdr{
		count:   binary.LittleEndian.Uint32(hdrs[o : o+4]),
		firstTx: binary.LittleEndian.Uint32(hdrs[o+4 : o+8]),
		lastTx:  binary.LittleEndian.Uint32(hdrs[o+8 : o+12]),
		endOff:  binary.LittleEndian.Uint32(hdrs[o+12 : o+16]),
	}
}

func appendChunkHdr(out []byte, count, firstTx, lastTx, endOff uint32) []byte {
	var b [16]byte
	binary.LittleEndian.PutUint32(b[0:4], count)
	binary.LittleEndian.PutUint32(b[4:8], firstTx)
	binary.LittleEndian.PutUint32(b[8:12], lastTx)
	binary.LittleEndian.PutUint32(b[12:16], endOff)
	return append(out, b[:]...)
}

func chunkPayload(hdrs, payloads []byte, ci int, ch chunkHdr) []byte {
	start := 0
	if ci > 0 {
		start = int(readChunkHdr(hdrs, ci-1).endOff)
	}
	end := int(ch.endOff)
	if start > end || end > len(payloads) {
		return nil
	}
	return payloads[start:end]
}

func readU16LE(pay []byte, idx int) uint16 {
	o := idx << 1
	return uint16(pay[o]) | (uint16(pay[o+1]) << 8)
}

func decodeChunkArray(ch chunkHdr, pay []byte, out *[SubblockLen]uint32) int {
	cnt := int(ch.count & chunkCntMask)
	if cnt > SubblockLen {
		cnt = SubblockLen
	}
	if (ch.count & chunkBitmapBit) != 0 {
		base := ch.firstTx
		n := 0
		bi := 0
		for bi+8 <= len(pay) && n < SubblockLen {
			w := binary.LittleEndian.Uint64(pay[bi : bi+8])
			bitBase := base + uint32(bi)*8
			for w != 0 && n < SubblockLen {
				tz := uint32(bits.TrailingZeros64(w))
				out[n] = bitBase + tz
				n++
				w &= w - 1
			}
			bi += 8
		}
		for bi < len(pay) && n < SubblockLen {
			b := pay[bi]
			bitBase := base + uint32(bi)*8
			for b != 0 && n < SubblockLen {
				tz := uint32(bits.TrailingZeros8(b))
				out[n] = bitBase + tz
				n++
				b &= b - 1
			}
			bi++
		}
		return n
	}
	if (ch.count & chunkU16Bit) != 0 {
		if cnt == 0 {
			return 0
		}
		out[0] = ch.firstTx
		inner := 0
		if cnt > 2 {
			inner = cnt - 2
		}
		if maxInner := len(pay) >> 1; inner > maxInner {
			inner = maxInner
		}
		for i := 0; i < inner; i++ {
			out[1+i] = ch.firstTx + uint32(readU16LE(pay, i))
		}
		if cnt >= 2 {
			out[1+inner] = ch.lastTx
			return 2 + inner
		}
		return 1
	}
	decodeDVChunk(cnt, ch.firstTx, pay, out)
	return cnt
}

func encodeChunkInto(chunk []uint32, basePayOff uint32, tmpHdrs, tmpPay []byte) ([]byte, []byte) {
	first, last := chunk[0], chunk[len(chunk)-1]
	span := last - first
	start := len(tmpPay)
	for j := 1; j < len(chunk); j++ {
		tmpPay = putVarint(chunk[j]-chunk[j-1], tmpPay)
	}
	dvBytes := len(tmpPay) - start
	var flags uint32
	if len(chunk) >= 16 && span < bitmapMaxSpan && int((span+8)/8) <= dvBytes {
		bmBytes := int((span + 8) / 8)
		tmpPay = tmpPay[:start]
		for k := 0; k < bmBytes; k++ {
			tmpPay = append(tmpPay, 0)
		}
		for _, tx := range chunk {
			r := int(tx - first)
			tmpPay[start+(r>>3)] |= 1 << uint(r&7)
		}
		flags = chunkBitmapBit
	} else if len(chunk) >= 8 && span <= math.MaxUint16 {
		tmpPay = tmpPay[:start]
		for j := 1; j < len(chunk)-1; j++ {
			d := uint16(chunk[j] - first)
			tmpPay = append(tmpPay, byte(d), byte(d>>8))
		}
		flags = chunkU16Bit
	}
	tmpHdrs = appendChunkHdr(tmpHdrs, uint32(len(chunk))|flags, first, last, basePayOff+uint32(len(tmpPay)))
	return tmpHdrs, tmpPay
}

func u16SeekGE(ch chunkHdr, pay []byte, target uint32) (uint32, bool) {
	if target <= ch.firstTx {
		return ch.firstTx, true
	}
	if target > ch.lastTx {
		return 0, false
	}
	rel := uint16(target - ch.firstTx)
	n := len(pay) >> 1
	l, r := 0, n
	for l < r {
		m := l + ((r - l) >> 1)
		if readU16LE(pay, m) < rel {
			l = m + 1
		} else {
			r = m
		}
	}
	if l < n {
		return ch.firstTx + uint32(readU16LE(pay, l)), true
	}
	return ch.lastTx, true
}

func u16SeekLE(ch chunkHdr, pay []byte, target uint32) (uint32, bool) {
	if target >= ch.lastTx {
		return ch.lastTx, true
	}
	if target < ch.firstTx {
		return 0, false
	}
	rel := uint16(target - ch.firstTx)
	n := len(pay) >> 1
	l, r := 0, n
	for l < r {
		m := l + ((r - l) >> 1)
		if readU16LE(pay, m) <= rel {
			l = m + 1
		} else {
			r = m
		}
	}
	if l > 0 {
		return ch.firstTx + uint32(readU16LE(pay, l-1)), true
	}
	return ch.firstTx, true
}

func bitmapSeekGE(firstTx uint32, pay []byte, target uint32) (uint32, bool) {
	rel := int(target - firstTx)
	bi := rel >> 3
	if bi >= len(pay) {
		return 0, false
	}
	b := pay[bi] >> uint(rel&7)
	if b != 0 {
		return target + uint32(bits.TrailingZeros8(b)), true
	}
	bi++
	for bi+8 <= len(pay) {
		w := binary.LittleEndian.Uint64(pay[bi : bi+8])
		if w != 0 {
			return firstTx + uint32(bi)*8 + uint32(bits.TrailingZeros64(w)), true
		}
		bi += 8
	}
	for bi < len(pay) {
		if pay[bi] != 0 {
			return firstTx + uint32(bi)*8 + uint32(bits.TrailingZeros8(pay[bi])), true
		}
		bi++
	}
	return 0, false
}

func bitmapSeekLE(firstTx uint32, pay []byte, target uint32) (uint32, bool) {
	if len(pay) == 0 {
		return 0, false
	}
	rel := int(target - firstTx)
	bi := rel >> 3
	mask := byte(0xff)
	if bi >= len(pay) {
		bi = len(pay) - 1
	} else {
		mask = byte((uint16(1) << uint((rel&7)+1)) - 1)
	}
	b := pay[bi] & mask
	if b != 0 {
		return firstTx + uint32(bi)*8 + uint32(7-bits.LeadingZeros8(b)), true
	}
	for bi >= 8 {
		bi -= 8
		w := binary.LittleEndian.Uint64(pay[bi : bi+8])
		if w != 0 {
			return firstTx + uint32(bi)*8 + uint32(63-bits.LeadingZeros64(w)), true
		}
	}
	for bi > 0 {
		bi--
		if pay[bi] != 0 {
			return firstTx + uint32(bi)*8 + uint32(7-bits.LeadingZeros8(pay[bi])), true
		}
	}
	return 0, false
}

func lazyChunkSeekGE(ch chunkHdr, pay []byte, target uint32) (uint32, bool) {
	if (ch.count & chunkBitmapBit) != 0 {
		return bitmapSeekGE(ch.firstTx, pay, target)
	}
	return u16SeekGE(ch, pay, target)
}

func lazyChunkSeekLE(ch chunkHdr, pay []byte, target uint32) (uint32, bool) {
	if (ch.count & chunkBitmapBit) != 0 {
		return bitmapSeekLE(ch.firstTx, pay, target)
	}
	return u16SeekLE(ch, pay, target)
}

func gallopFirstFalse(lo, hi int, pred func(int) bool) int {
	if lo >= hi || !pred(lo) {
		return lo
	}
	step := 1
	l := lo
	for l+step < hi && pred(l+step) {
		l += step
		step <<= 1
	}
	r := l + step + 1
	if r > hi {
		r = hi
	}
	l++
	for l < r {
		m := l + ((r - l) >> 1)
		if pred(m) {
			l = m + 1
		} else {
			r = m
		}
	}
	return l
}

func gallopLastFalse(lo, hi int, pred func(int) bool) (int, bool) {
	if lo >= hi {
		return 0, false
	}
	r := hi - 1
	if !pred(r) {
		return r, true
	}
	step := 1
	for r > lo+step && pred(r-step) {
		r -= step
		step <<= 1
	}
	l := lo
	if r > lo+step {
		l = r - step
	}
	for l < r {
		m := l + ((r - l) >> 1)
		if pred(m) {
			r = m
		} else {
			l = m + 1
		}
	}
	if l == lo {
		return 0, false
	}
	return l - 1, true
}

func findFirstChunkGE(hdrs []byte, nChunks int, target uint32) int {
	l, r := 0, nChunks
	for l < r {
		m := l + ((r - l) >> 1)
		if readChunkHdr(hdrs, m).lastTx < target {
			l = m + 1
		} else {
			r = m
		}
	}
	return l
}

func findLastChunkLE(hdrs []byte, nChunks int, target uint32) (int, bool) {
	l, r := 0, nChunks
	for l < r {
		m := l + ((r - l) >> 1)
		if readChunkHdr(hdrs, m).firstTx <= target {
			l = m + 1
		} else {
			r = m
		}
	}
	if l == 0 {
		return 0, false
	}
	return l - 1, true
}

// --- HistSlice & Lazy Zero-Decode HistIter ---

type sliceKind uint8

const (
	sliceEmpty sliceKind = iota
	sliceInline1
	sliceInline2
	sliceFlat
	sliceChunked
)

type HistSlice struct {
	kind       sliceKind
	tx0        uint32
	tx1        uint32
	totalCount uint32
	lastTx     uint32
	nChunks    int
	hdrs       []byte
	payloads   []byte
}

func decodeVal40From(a []byte, val40 uint64) HistSlice {
	if (val40 & arenaBit) == 0 {
		tx0 := uint32(val40)
		d7 := uint32((val40 >> 32) & 0x7f)
		if d7 == 0 {
			return HistSlice{kind: sliceInline1, tx0: tx0}
		}
		return HistSlice{kind: sliceInline2, tx0: tx0, tx1: tx0 + d7}
	}
	off := int(val40 & off39Mask)
	if off+4 > len(a) {
		return HistSlice{}
	}
	w0 := binary.LittleEndian.Uint32(a[off : off+4])
	if (w0 & chunkedBit) == 0 {
		cnt := w0 & 0xffff
		blen := int(w0 >> 16)
		if cnt == 0 || cnt > SubblockLen || off+4+blen > len(a) {
			return HistSlice{}
		}
		return HistSlice{kind: sliceFlat, totalCount: cnt, payloads: a[off+4 : off+4+blen]}
	}
	if off+12 > len(a) {
		return HistSlice{}
	}
	lastTx := binary.LittleEndian.Uint32(a[off+4 : off+8])
	nChunks := int(binary.LittleEndian.Uint32(a[off+8 : off+12]))
	hdrsStart := off + 12
	hdrsEnd := hdrsStart + nChunks*16
	if nChunks == 0 || hdrsEnd > len(a) {
		return HistSlice{}
	}
	hdrs := a[hdrsStart:hdrsEnd]
	payLen := int(readChunkHdr(hdrs, nChunks-1).endOff)
	if hdrsEnd+payLen > len(a) {
		return HistSlice{}
	}
	return HistSlice{
		kind:       sliceChunked,
		totalCount: w0 & cntMask,
		lastTx:     lastTx,
		nChunks:    nChunks,
		hdrs:       hdrs,
		payloads:   a[hdrsEnd : hdrsEnd+payLen],
	}
}

func (s HistSlice) isEmpty() bool { return s.kind == sliceEmpty }

func (s HistSlice) bounds() (uint32, uint32, bool) {
	switch s.kind {
	case sliceInline1:
		return s.tx0, s.tx0, true
	case sliceInline2:
		return s.tx0, s.tx1, true
	case sliceFlat:
		if s.totalCount == 0 {
			return 0, 0, false
		}
		a, b := flatFirstLast(s.totalCount, s.payloads)
		return a, b, true
	case sliceChunked:
		if s.nChunks == 0 {
			return 0, 0, false
		}
		return readChunkHdr(s.hdrs, 0).firstTx, s.lastTx, true
	default:
		return 0, 0, false
	}
}

func (s HistSlice) estCountInRange(lo, hi uint32) uint64 {
	if lo > hi {
		return 0
	}
	switch s.kind {
	case sliceInline1:
		if s.tx0 >= lo && s.tx0 <= hi {
			return 1
		}
		return 0
	case sliceInline2:
		var c uint64
		if s.tx0 >= lo && s.tx0 <= hi {
			c++
		}
		if s.tx1 >= lo && s.tx1 <= hi {
			c++
		}
		return c
	case sliceFlat:
		if s.totalCount == 0 {
			return 0
		}
		a, b := flatFirstLast(s.totalCount, s.payloads)
		if b < lo || a > hi {
			return 0
		}
		return uint64(s.totalCount)
	case sliceChunked:
		if s.nChunks == 0 || s.lastTx < lo {
			return 0
		}
		if lo == 0 && hi >= s.lastTx {
			return uint64(s.totalCount)
		}
		firstC := 0
		if lo > 0 && lo > readChunkHdr(s.hdrs, 0).firstTx {
			firstC = findFirstChunkGE(s.hdrs, s.nChunks, lo)
		}
		if firstC >= s.nChunks {
			return 0
		}
		lastC := s.nChunks - 1
		if hi < s.lastTx {
			lc, ok := findLastChunkLE(s.hdrs, s.nChunks, hi)
			if !ok || lc < firstC {
				return 0
			}
			lastC = lc
		}
		return uint64(lastC-firstC+1) * SubblockLen
	default:
		return 0
	}
}

type histIter struct {
	buf         [SubblockLen]uint32
	pos         int
	end         int
	desc        bool
	lo          uint32
	hi          uint32
	hdrs        []byte
	payloads    []byte
	nChunks     int
	curChunk    int
	minChunk    int
	maxChunk    int
	curCh       chunkHdr
	chunkLoaded bool
	lazyVal     uint32
	exhausted   bool
}

func newHistIter(sl HistSlice, lo, hi uint32, desc bool) *histIter {
	it := &histIter{desc: desc, lo: lo, hi: hi, chunkLoaded: true, exhausted: true}
	if lo > hi || sl.kind == sliceEmpty {
		return it
	}
	var n int
	switch sl.kind {
	case sliceInline1:
		it.buf[0] = sl.tx0
		n = 1
	case sliceInline2:
		it.buf[0] = sl.tx0
		it.buf[1] = sl.tx1
		n = 2
	case sliceFlat:
		if sl.totalCount == 0 {
			return it
		}
		first, _ := getVarint(sl.payloads, 0)
		if first > hi {
			return it
		}
		n = int(sl.totalCount)
		decodeDVArray(n, sl.payloads, &it.buf)
	case sliceChunked:
		if sl.nChunks == 0 || sl.lastTx < lo {
			return it
		}
		minC := 0
		if lo > 0 && readChunkHdr(sl.hdrs, 0).lastTx < lo {
			minC = findFirstChunkGE(sl.hdrs, sl.nChunks, lo)
		}
		if minC >= sl.nChunks {
			return it
		}
		maxC := sl.nChunks - 1
		if hi < sl.lastTx {
			mc, ok := findLastChunkLE(sl.hdrs, sl.nChunks, hi)
			if !ok {
				return it
			}
			maxC = mc
		}
		if minC > maxC {
			return it
		}
		it.hdrs = sl.hdrs
		it.payloads = sl.payloads
		it.nChunks = sl.nChunks
		it.minChunk = minC
		it.maxChunk = maxC
		it.chunkLoaded = false
		it.exhausted = false
		if desc {
			it.pointChunk(maxC)
		} else {
			it.pointChunk(minC)
		}
		return it
	}
	if it.buf[n-1] < lo || it.buf[0] > hi {
		return it
	}
	s := 0
	for l, r := 0, n; l < r; {
		m := l + ((r - l) >> 1)
		if it.buf[m] < lo {
			l = m + 1
		} else {
			r = m
		}
		s = l
	}
	e := 0
	for l, r := 0, n; l < r; {
		m := l + ((r - l) >> 1)
		if it.buf[m] <= hi {
			l = m + 1
		} else {
			r = m
		}
		e = l
	}
	if s < e {
		it.pos = s
		it.end = e
		it.exhausted = false
	}
	return it
}

func (it *histIter) pointChunk(ci int) {
	it.curChunk = ci
	ch := readChunkHdr(it.hdrs, ci)
	it.curCh = ch
	if ch.firstTx >= it.lo && ch.lastTx <= it.hi {
		it.chunkLoaded = false
		if it.desc {
			it.lazyVal = ch.lastTx
		} else {
			it.lazyVal = ch.firstTx
		}
	} else {
		if !it.loadCurrentChunk() {
			it.advanceChunk()
		}
	}
}

func (it *histIter) loadCurrentChunk() bool {
	ch := it.curCh
	pay := chunkPayload(it.hdrs, it.payloads, it.curChunk, ch)
	cnt := decodeChunkArray(ch, pay, &it.buf)
	s := 0
	if ch.firstTx < it.lo {
		l, r := 0, cnt
		for l < r {
			m := l + ((r - l) >> 1)
			if it.buf[m] < it.lo {
				l = m + 1
			} else {
				r = m
			}
		}
		s = l
	}
	e := cnt
	if ch.lastTx > it.hi {
		l, r := 0, cnt
		for l < r {
			m := l + ((r - l) >> 1)
			if it.buf[m] <= it.hi {
				l = m + 1
			} else {
				r = m
			}
		}
		e = l
	}
	it.pos = s
	it.end = e
	it.chunkLoaded = true
	return s < e
}

func (it *histIter) advanceChunk() {
	if it.nChunks == 0 {
		it.exhausted = true
		return
	}
	for {
		if it.desc {
			if it.curChunk <= it.minChunk {
				it.exhausted = true
				return
			}
			it.curChunk--
		} else {
			if it.curChunk >= it.maxChunk {
				it.exhausted = true
				return
			}
			it.curChunk++
		}
		ch := readChunkHdr(it.hdrs, it.curChunk)
		it.curCh = ch
		if ch.firstTx >= it.lo && ch.lastTx <= it.hi {
			it.chunkLoaded = false
			if it.desc {
				it.lazyVal = ch.lastTx
			} else {
				it.lazyVal = ch.firstTx
			}
			return
		}
		if it.loadCurrentChunk() {
			return
		}
	}
}

func (it *histIter) curr() (uint32, bool) {
	if it.exhausted {
		return 0, false
	}
	if !it.chunkLoaded {
		return it.lazyVal, true
	}
	if it.pos >= it.end {
		return 0, false
	}
	if it.desc {
		return it.buf[it.end-1], true
	}
	return it.buf[it.pos], true
}

func (it *histIter) advance() (uint32, bool) {
	if it.exhausted {
		return 0, false
	}
	if !it.chunkLoaded {
		ch := it.curCh
		if (ch.count & chunkLazyMask) != 0 {
			pay := chunkPayload(it.hdrs, it.payloads, it.curChunk, ch)
			var next uint32
			var ok bool
			if it.desc {
				if it.lazyVal > ch.firstTx {
					next, ok = lazyChunkSeekLE(ch, pay, it.lazyVal-1)
				}
			} else if it.lazyVal < ch.lastTx {
				next, ok = lazyChunkSeekGE(ch, pay, it.lazyVal+1)
			}
			if ok && next >= it.lo && next <= it.hi {
				it.lazyVal = next
				return next, true
			}
			it.advanceChunk()
			return it.curr()
		}
		prev := it.lazyVal
		if !it.loadCurrentChunk() {
			it.advanceChunk()
			return it.curr()
		}
		if it.desc {
			if it.end > it.pos && it.buf[it.end-1] == prev {
				it.end--
			}
		} else if it.pos < it.end && it.buf[it.pos] == prev {
			it.pos++
		}
		if it.pos >= it.end {
			it.advanceChunk()
		}
		return it.curr()
	}
	if it.desc {
		if it.end > it.pos {
			it.end--
		}
	} else if it.pos < it.end {
		it.pos++
	}
	if it.pos >= it.end {
		it.advanceChunk()
	}
	return it.curr()
}

func (it *histIter) seek(target uint32) (uint32, bool) {
	cur, ok := it.curr()
	if !ok {
		return 0, false
	}
	if !it.desc {
		if cur >= target {
			return cur, true
		}
		if target > it.hi {
			it.exhausted = true
			return 0, false
		}
		if !it.chunkLoaded {
			if target > it.curCh.lastTx {
				nc := gallopFirstFalse(it.curChunk+1, it.maxChunk+1, func(m int) bool {
					return readChunkHdr(it.hdrs, m).lastTx < target
				})
				if nc > it.maxChunk {
					it.exhausted = true
					return 0, false
				}
				it.pointChunk(nc)
				if it.exhausted {
					return 0, false
				}
				cur, _ = it.curr()
				if cur >= target {
					return cur, true
				}
			}
			if !it.chunkLoaded && (it.curCh.count&chunkLazyMask) != 0 {
				pay := chunkPayload(it.hdrs, it.payloads, it.curChunk, it.curCh)
				if v, ok := lazyChunkSeekGE(it.curCh, pay, target); ok && v <= it.hi {
					it.lazyVal = v
					return v, true
				}
				it.advanceChunk()
				return it.curr()
			}
			if !it.chunkLoaded && !it.loadCurrentChunk() {
				it.advanceChunk()
				return it.curr()
			}
		} else if it.nChunks > 0 && target > it.buf[it.end-1] {
			nc := gallopFirstFalse(it.curChunk+1, it.maxChunk+1, func(m int) bool {
				return readChunkHdr(it.hdrs, m).lastTx < target
			})
			if nc > it.maxChunk {
				it.exhausted = true
				return 0, false
			}
			it.pointChunk(nc)
			if it.exhausted {
				return 0, false
			}
			cur, _ = it.curr()
			if cur >= target {
				return cur, true
			}
			if !it.chunkLoaded && (it.curCh.count&chunkLazyMask) != 0 {
				pay := chunkPayload(it.hdrs, it.payloads, it.curChunk, it.curCh)
				if v, ok := lazyChunkSeekGE(it.curCh, pay, target); ok && v <= it.hi {
					it.lazyVal = v
					return v, true
				}
				it.advanceChunk()
				return it.curr()
			}
			if !it.chunkLoaded && !it.loadCurrentChunk() {
				it.advanceChunk()
				return it.curr()
			}
		}
		it.pos = gallopFirstFalse(it.pos, it.end, func(m int) bool { return it.buf[m] < target })
		if it.pos >= it.end {
			it.advanceChunk()
		}
		return it.curr()
	}
	// DESC
	if cur <= target {
		return cur, true
	}
	if target < it.lo {
		it.exhausted = true
		return 0, false
	}
	if !it.chunkLoaded {
		if target < it.curCh.firstTx {
			nc, ok := gallopLastFalse(it.minChunk, it.curChunk, func(m int) bool {
				return readChunkHdr(it.hdrs, m).firstTx > target
			})
			if !ok {
				it.exhausted = true
				return 0, false
			}
			it.pointChunk(nc)
			if it.exhausted {
				return 0, false
			}
			cur, _ = it.curr()
			if cur <= target {
				return cur, true
			}
		}
		if !it.chunkLoaded && (it.curCh.count&chunkLazyMask) != 0 {
			pay := chunkPayload(it.hdrs, it.payloads, it.curChunk, it.curCh)
			if v, ok := lazyChunkSeekLE(it.curCh, pay, target); ok && v >= it.lo {
				it.lazyVal = v
				return v, true
			}
			it.advanceChunk()
			return it.curr()
		}
		if !it.chunkLoaded && !it.loadCurrentChunk() {
			it.advanceChunk()
			return it.curr()
		}
	} else if it.nChunks > 0 && target < it.buf[it.pos] {
		nc, ok := gallopLastFalse(it.minChunk, it.curChunk, func(m int) bool {
			return readChunkHdr(it.hdrs, m).firstTx > target
		})
		if !ok {
			it.exhausted = true
			return 0, false
		}
		it.pointChunk(nc)
		if it.exhausted {
			return 0, false
		}
		cur, _ = it.curr()
		if cur <= target {
			return cur, true
		}
		if !it.chunkLoaded && (it.curCh.count&chunkLazyMask) != 0 {
			pay := chunkPayload(it.hdrs, it.payloads, it.curChunk, it.curCh)
			if v, ok := lazyChunkSeekLE(it.curCh, pay, target); ok && v >= it.lo {
				it.lazyVal = v
				return v, true
			}
			it.advanceChunk()
			return it.curr()
		}
		if !it.chunkLoaded && !it.loadCurrentChunk() {
			it.advanceChunk()
			return it.curr()
		}
	}
	idx, found := gallopLastFalse(it.pos, it.end, func(m int) bool { return it.buf[m] > target })
	if found {
		it.end = idx + 1
	} else {
		it.end = it.pos
		it.advanceChunk()
	}
	return it.curr()
}

func (it *histIter) batchSpan() (uint32, uint32, int, int, bool) {
	if it.exhausted {
		return 0, 0, 0, 0, false
	}
	if !it.chunkLoaded {
		return it.curCh.firstTx, it.curCh.lastTx, int(it.curCh.count & chunkCntMask), it.curChunk + 1, true
	}
	if it.pos < it.end {
		cid := 0
		if it.nChunks > 0 {
			cid = it.curChunk + 1
		}
		return it.buf[it.pos], it.buf[it.end-1], it.end - it.pos, cid, true
	}
	return 0, 0, 0, 0, false
}

func (it *histIter) prefetchSpan(loT, hiT uint32, estProbes int) bool {
	if it.nChunks < 8 || it.exhausted || loT > hiT || estProbes < 8 {
		return false
	}
	cLo := it.minChunk
	if loT > readChunkHdr(it.hdrs, it.minChunk).lastTx {
		cLo = findFirstChunkGE(it.hdrs, it.nChunks, loT)
		if cLo < it.minChunk {
			cLo = it.minChunk
		} else if cLo > it.maxChunk {
			cLo = it.maxChunk
		}
	}
	cHi := it.maxChunk
	if hiT < readChunkHdr(it.hdrs, it.maxChunk).firstTx {
		if lc, ok := findLastChunkLE(it.hdrs, it.nChunks, hiT); ok {
			cHi = lc
		} else {
			cHi = it.minChunk
		}
		if cHi < it.minChunk {
			cHi = it.minChunk
		} else if cHi > it.maxChunk {
			cHi = it.maxChunk
		}
	}
	if cHi < cLo+4 {
		return false
	}
	pStart := 0
	if cLo > 0 {
		pStart = int(readChunkHdr(it.hdrs, cLo-1).endOff)
	}
	pEnd := int(readChunkHdr(it.hdrs, cHi).endOff)
	if pEnd <= pStart || pEnd > len(it.payloads) {
		return false
	}
	spanBytes := pEnd - pStart
	if spanBytes < 16384 || spanBytes > (8<<20) {
		return false
	}
	if estProbes < 16 && spanBytes > estProbes*16384 {
		return false
	}
	probe := pStart
	if !it.desc && pEnd-4096 > pStart {
		probe = pEnd - 4096
	}
	if isPageResident(it.payloads[probe:pEnd]) {
		return true
	}
	hStart, hEnd := cLo*16, (cHi+1)*16
	if hEnd-hStart >= 8192 {
		adviseSlice(it.hdrs[hStart:hEnd], madvWillNeed)
	}
	if it.desc && spanBytes > 262144 {
		for end := pEnd; end > pStart; {
			start := end - 262144
			if start < pStart {
				start = pStart
			}
			adviseSlice(it.payloads[start:end], madvWillNeed)
			end = start
		}
	} else {
		adviseSlice(it.payloads[pStart:pEnd], madvWillNeed)
	}
	return false
}

// --- Generic Leapfrog CNF Cursor (shared by HistorySegment and LiveRam) ---

type orderedU interface{ ~uint32 | ~uint64 }

type seekCursor[T orderedU] interface {
	curr() (T, bool)
	advance() (T, bool)
	seek(target T) (T, bool)
	batchSpan() (uint32, uint32, int, int, bool)
	prefetchSpan(loT, hiT uint32, estProbes int) bool
}

type orCursor[T orderedU] struct {
	single seekCursor[T]
	iters  []seekCursor[T]
	desc   bool
	cur    T
	hasCur bool
}

func newOrCursor[T orderedU](iters []seekCursor[T], desc bool) *orCursor[T] {
	if len(iters) == 0 {
		return nil
	}
	if len(iters) == 1 {
		return &orCursor[T]{single: iters[0], desc: desc}
	}
	oc := &orCursor[T]{iters: iters, desc: desc}
	oc.cur, oc.hasCur = oc.pickBest()
	if !oc.hasCur {
		return nil
	}
	return oc
}

func (o *orCursor[T]) pickBest() (T, bool) {
	var best T
	ok := false
	for _, it := range o.iters {
		if v, has := it.curr(); has {
			if !ok || (o.desc && v > best) || (!o.desc && v < best) {
				best = v
				ok = true
			}
		}
	}
	return best, ok
}

func (o *orCursor[T]) curr() (T, bool) {
	if o.single != nil {
		return o.single.curr()
	}
	return o.cur, o.hasCur
}

func (o *orCursor[T]) advance() (T, bool) {
	if o.single != nil {
		return o.single.advance()
	}
	if !o.hasCur {
		return 0, false
	}
	prev := o.cur
	for _, it := range o.iters {
		if v, ok := it.curr(); ok && v == prev {
			it.advance()
		}
	}
	o.cur, o.hasCur = o.pickBest()
	return o.cur, o.hasCur
}

func (o *orCursor[T]) seek(target T) (T, bool) {
	if o.single != nil {
		return o.single.seek(target)
	}
	if !o.hasCur {
		return 0, false
	}
	if (!o.desc && o.cur >= target) || (o.desc && o.cur <= target) {
		return o.cur, true
	}
	var best T
	ok := false
	for _, it := range o.iters {
		if v, has := it.seek(target); has {
			if !ok || (o.desc && v > best) || (!o.desc && v < best) {
				best = v
				ok = true
			}
		}
	}
	o.cur, o.hasCur = best, ok
	return best, ok
}

func (o *orCursor[T]) batchSpan() (uint32, uint32, int, int, bool) {
	if o.single != nil {
		return o.single.batchSpan()
	}
	return 0, 0, 0, 0, false
}

func (o *orCursor[T]) prefetchSpan(loT, hiT uint32, estProbes int) bool {
	if o.single != nil {
		return o.single.prefetchSpan(loT, hiT, estProbes)
	}
	allHot := true
	for _, it := range o.iters {
		if !it.prefetchSpan(loT, hiT, estProbes) {
			allHot = false
		}
	}
	return allHot
}

type andCursor[T orderedU] struct {
	clauses           []*orCursor[T]
	lastPrefetchChunk int
	prefetchHot       bool
	done              bool
}

func newAndCursor[T orderedU](clauses []*orCursor[T], enablePrefetch bool) *andCursor[T] {
	if len(clauses) == 0 {
		return &andCursor[T]{done: true, prefetchHot: true, lastPrefetchChunk: -1}
	}
	c := &andCursor[T]{
		clauses:           clauses,
		lastPrefetchChunk: -1,
		prefetchHot:       !enablePrefetch || len(clauses) < 2,
	}
	c.maybePrefetch()
	return c
}

func (c *andCursor[T]) maybePrefetch() {
	if c.prefetchHot || len(c.clauses) < 2 {
		return
	}
	loT, hiT, cnt, cid, ok := c.clauses[0].batchSpan()
	if !ok || cid == c.lastPrefetchChunk {
		return
	}
	c.lastPrefetchChunk = cid
	allHot := true
	for _, cl := range c.clauses[1:] {
		if !cl.prefetchSpan(loT, hiT, cnt) {
			allHot = false
		}
	}
	if allHot {
		c.prefetchHot = true
	}
}

func (c *andCursor[T]) next() (T, bool) {
	if c.done || len(c.clauses) == 0 {
		return 0, false
	}
	if len(c.clauses) == 1 {
		v, ok := c.clauses[0].curr()
		if !ok {
			c.done = true
			return 0, false
		}
		if _, more := c.clauses[0].advance(); !more {
			c.done = true
		}
		return v, true
	}
	c.maybePrefetch()
	target, ok := c.clauses[0].curr()
	if !ok {
		c.done = true
		return 0, false
	}
	k := len(c.clauses)
	i, matched := 1, 1
	for {
		v, has := c.clauses[i].seek(target)
		if !has {
			c.done = true
			return 0, false
		}
		if v == target {
			matched++
			if matched == k {
				if _, more := c.clauses[0].advance(); !more {
					c.done = true
				}
				return target, true
			}
		} else {
			target = v
			matched = 1
			if i == 0 {
				c.maybePrefetch()
			}
		}
		i++
		if i == k {
			i = 0
		}
	}
}

// --- HistorySegment ---

type HistorySegment struct {
	ID            uint64
	DirPath       string
	ArenaPath     string
	FusePath      string
	BlkPath       string
	LoBlock       uint64
	HiBlock       uint64
	Flags         uint32
	HiHash        [32]byte
	TotalTxs      uint32
	AllTracedFlag bool

	dirMap        []byte
	arenaMap      []byte
	blkMap        []byte
	fuse          *ShardedFuse8
	txCum         []uint32
	buckets       []uint32
	tracedBitsOff int
	slotsOff      int
	fuseSize      uint64
}

func OpenHistorySegment(dir string, id uint64, requireBlk bool) (*HistorySegment, error) {
	return openHistorySegmentInner(dir, id, requireBlk, true)
}

func OpenHistorySegmentUnverified(dir string, id uint64) (*HistorySegment, error) {
	return openHistorySegmentInner(dir, id, false, false)
}

func openHistorySegmentInner(dir string, id uint64, requireBlk, verifyCRC bool) (*HistorySegment, error) {
	name := segName(id)
	dirPath := filepath.Join(dir, name+".dir")
	arenaPath := filepath.Join(dir, name+".arena")
	fusePath := filepath.Join(dir, name+".fuse")
	blkPath := filepath.Join(dir, name+".blk")

	if verifyCRC {
		if err := verifyFileCRC(dirPath, name+".dir"); err != nil {
			return nil, err
		}
		if err := verifyFileCRC(arenaPath, name+".arena"); err != nil {
			return nil, err
		}
	}
	dirMap, err := mmapRO(dirPath)
	if err != nil {
		return nil, err
	}
	adviseSlice(dirMap, madvRandom)
	cleanup := func(e error) (*HistorySegment, error) {
		munmapSlice(dirMap)
		return nil, e
	}
	if len(dirMap) < histHdrLen+8 || string(dirMap[0:8]) != histMagic || string(dirMap[len(dirMap)-4:]) != footerMagic {
		return cleanup(fmt.Errorf("%s.dir: bad HIST0003 magic or HEND footer", name))
	}
	loBlock := binary.LittleEndian.Uint64(dirMap[8:16])
	hiBlock := binary.LittleEndian.Uint64(dirMap[16:24])
	if hiBlock < loBlock {
		return cleanup(fmt.Errorf("%s.dir: bad block range", name))
	}
	totalTxs := binary.LittleEndian.Uint32(dirMap[24:28])
	flags := binary.LittleEndian.Uint32(dirMap[28:32])
	if (flags &^ histKnownFlags) != 0 {
		return cleanup(fmt.Errorf("%s.dir: unknown HIST0003 flags 0x%x", name, flags))
	}
	totalKeys := binary.LittleEndian.Uint64(dirMap[32:40])
	txCumOff := int(binary.LittleEndian.Uint64(dirMap[40:48]))
	bucketsOff := int(binary.LittleEndian.Uint64(dirMap[48:56]))
	slotsOff := int(binary.LittleEndian.Uint64(dirMap[56:64]))
	var hiHash [32]byte
	copy(hiHash[:], dirMap[64:96])
	tracedBitsOff := int(binary.LittleEndian.Uint64(dirMap[96:104]))
	tracedBitsLen := int(binary.LittleEndian.Uint64(dirMap[104:112]))

	bodyEnd := len(dirMap) - 8
	nBlksU64 := hiBlock - loBlock + 1
	if totalKeys > math.MaxUint32 || nBlksU64 > uint64(bodyEnd/4) {
		return cleanup(fmt.Errorf("%s.dir: header bounds overflow", name))
	}
	nBlks := int(nBlksU64)
	if txCumOff < histHdrLen ||
		txCumOff+(nBlks+1)*4 > bodyEnd ||
		tracedBitsLen < (nBlks+7)/8 ||
		tracedBitsOff+tracedBitsLen > bodyEnd ||
		bucketsOff+(numBuckets+1)*8 > bodyEnd ||
		slotsOff+int(totalKeys)*8 > bodyEnd {
		return cleanup(fmt.Errorf("%s.dir: truncated or corrupt section bounds", name))
	}

	arenaMap, err := mmapRO(arenaPath)
	if err != nil {
		return cleanup(err)
	}
	adviseSlice(arenaMap, madvRandom)
	cleanup2 := func(e error) (*HistorySegment, error) {
		munmapSlice(arenaMap)
		munmapSlice(dirMap)
		return nil, e
	}
	if len(arenaMap) < 8 || string(arenaMap[len(arenaMap)-4:]) != footerMagic {
		return cleanup2(fmt.Errorf("%s.arena: missing HEND footer", name))
	}

	fuseRaw, err := os.ReadFile(fusePath)
	if err != nil {
		return cleanup2(err)
	}
	if err := verifyFooterCRC(fuseRaw, name+".fuse"); err != nil {
		return cleanup2(err)
	}
	fuse, err := ParseShardedFuse8(fuseRaw[:len(fuseRaw)-8])
	if err != nil {
		return cleanup2(err)
	}

	var blkMap []byte
	usedBlkPath := ""
	if _, statErr := os.Stat(blkPath); statErr == nil {
		if verifyCRC {
			if err := verifyFileCRC(blkPath, name+".blk"); err != nil {
				return cleanup2(err)
			}
		}
		bm, berr := mmapRO(blkPath)
		if berr != nil {
			return cleanup2(berr)
		}
		adviseSlice(bm, madvRandom)
		if len(bm) < blkHdrLen+nBlks*brefRecLen+8 || string(bm[0:8]) != blkMagic || string(bm[len(bm)-4:]) != footerMagic ||
			binary.LittleEndian.Uint64(bm[8:16]) != loBlock || binary.LittleEndian.Uint64(bm[16:24]) != hiBlock {
			munmapSlice(bm)
			return cleanup2(fmt.Errorf("%s.blk: bad MIPB0001 header or bounds", name))
		}
		blkMap = bm
		usedBlkPath = blkPath
	} else if requireBlk || (flags&HistFlagHasBlk) != 0 {
		return cleanup2(fmt.Errorf("%s.blk missing", name))
	}

	allTraced := true
	for i := 0; i < nBlks; i++ {
		if (dirMap[tracedBitsOff+(i>>3)] & (1 << uint(i&7))) == 0 {
			allTraced = false
			break
		}
	}

	txCum := make([]uint32, nBlks+1)
	var prevTx uint32
	for i := 0; i <= nBlks; i++ {
		v := binary.LittleEndian.Uint32(dirMap[txCumOff+i*4 : txCumOff+i*4+4])
		if (i == 0 && v != 0) || (i > 0 && v < prevTx) {
			munmapSlice(blkMap)
			return cleanup2(fmt.Errorf("%s.dir: non-monotonic tx_cum", name))
		}
		prevTx = v
		txCum[i] = v
	}
	if prevTx != totalTxs {
		munmapSlice(blkMap)
		return cleanup2(fmt.Errorf("%s.dir: tx_cum tail %d != total_txs %d", name, prevTx, totalTxs))
	}

	buckets := make([]uint32, numBuckets+1)
	var prevB uint64
	for i := 0; i <= numBuckets; i++ {
		v := binary.LittleEndian.Uint64(dirMap[bucketsOff+i*8 : bucketsOff+i*8+8])
		if (i == 0 && v != 0) || v > totalKeys || (i > 0 && v < prevB) {
			munmapSlice(blkMap)
			return cleanup2(fmt.Errorf("%s.dir: corrupt bucket offsets", name))
		}
		prevB = v
		buckets[i] = uint32(v)
	}
	if prevB != totalKeys {
		munmapSlice(blkMap)
		return cleanup2(fmt.Errorf("%s.dir: buckets tail %d != total_keys %d", name, prevB, totalKeys))
	}

	return &HistorySegment{
		ID:            id,
		DirPath:       dirPath,
		ArenaPath:     arenaPath,
		FusePath:      fusePath,
		BlkPath:       usedBlkPath,
		LoBlock:       loBlock,
		HiBlock:       hiBlock,
		Flags:         flags,
		HiHash:        hiHash,
		TotalTxs:      totalTxs,
		AllTracedFlag: allTraced,
		dirMap:        dirMap,
		arenaMap:      arenaMap,
		blkMap:        blkMap,
		fuse:          fuse,
		txCum:         txCum,
		buckets:       buckets,
		tracedBitsOff: tracedBitsOff,
		slotsOff:      slotsOff,
		fuseSize:      uint64(len(fuseRaw)),
	}, nil
}

func (s *HistorySegment) Close() {
	if s == nil {
		return
	}
	munmapSlice(s.dirMap)
	munmapSlice(s.arenaMap)
	munmapSlice(s.blkMap)
	s.dirMap, s.arenaMap, s.blkMap = nil, nil, nil
}

func (s *HistorySegment) VerifyIntegrity() error {
	if err := verifyFileCRC(s.DirPath, s.DirPath); err != nil {
		return err
	}
	if err := verifyFileCRC(s.ArenaPath, s.ArenaPath); err != nil {
		return err
	}
	fuseRaw, err := os.ReadFile(s.FusePath)
	if err != nil {
		return err
	}
	if err := verifyFooterCRC(fuseRaw, s.FusePath); err != nil {
		return err
	}
	if s.BlkPath != "" {
		if err := verifyFileCRC(s.BlkPath, s.BlkPath); err != nil {
			return err
		}
	}
	return nil
}

func (s *HistorySegment) NumBlocks() int { return int(s.HiBlock-s.LoBlock) + 1 }

func (s *HistorySegment) TotalBytes() uint64 {
	return uint64(len(s.dirMap)) + uint64(len(s.arenaMap)) + s.fuseSize + uint64(len(s.blkMap))
}

func (s *HistorySegment) IsBlockTraced(blk uint64) bool {
	if blk < s.LoBlock || blk > s.HiBlock {
		return false
	}
	if s.AllTracedFlag {
		return true
	}
	i := int(blk - s.LoBlock)
	return (s.dirMap[s.tracedBitsOff+(i>>3)] & (1 << uint(i&7))) != 0
}

func (s *HistorySegment) AllTracedIn(lo, hi uint64) bool {
	a := max(lo, s.LoBlock)
	b := min(hi, s.HiBlock)
	if a > b || s.AllTracedFlag {
		return true
	}
	bitsSlice := s.dirMap[s.tracedBitsOff:]
	i := int(a - s.LoBlock)
	end := int(b-s.LoBlock) + 1
	for i < end && (i&7) != 0 {
		if (bitsSlice[i>>3] & (1 << uint(i&7))) == 0 {
			return false
		}
		i++
	}
	if i >= end {
		return true
	}
	byteI := i >> 3
	fullBytes := end >> 3
	for byteI+8 <= fullBytes {
		if binary.LittleEndian.Uint64(bitsSlice[byteI:byteI+8]) != math.MaxUint64 {
			return false
		}
		byteI += 8
	}
	for byteI < fullBytes {
		if bitsSlice[byteI] != 0xff {
			return false
		}
		byteI++
	}
	for i = byteI << 3; i < end; i++ {
		if (bitsSlice[i>>3] & (1 << uint(i&7))) == 0 {
			return false
		}
	}
	return true
}

func (s *HistorySegment) BlockRefAt(blk uint64) (BlockRef, bool) {
	if blk < s.LoBlock || blk > s.HiBlock || len(s.blkMap) == 0 {
		return BlockRef{}, false
	}
	off := blkHdrLen + int(blk-s.LoBlock)*brefRecLen
	var r BlockRef
	r.Number = blk
	copy(r.Hash[:], s.blkMap[off:off+32])
	copy(r.ParentHash[:], s.blkMap[off+32:off+64])
	copy(r.Miner[:], s.blkMap[off+64:off+84])
	r.Timestamp = binary.LittleEndian.Uint64(s.blkMap[off+84 : off+92])
	return r, true
}

func (s *HistorySegment) RangeTxBounds(loBlk, hiBlk uint64) (uint32, uint32, bool) {
	a := max(loBlk, s.LoBlock)
	b := min(hiBlk, s.HiBlock)
	if a > b {
		return 0, 0, false
	}
	lo := s.txCum[a-s.LoBlock]
	hiExcl := s.txCum[b-s.LoBlock+1]
	if hiExcl <= lo {
		return 0, 0, false
	}
	return lo, hiExcl - 1, true
}

func (s *HistorySegment) LocalTxToBlock(localTx uint32) (uint64, uint32, bool) {
	n := s.NumBlocks()
	lo, hi := 0, n
	for lo < hi {
		mid := lo + ((hi - lo) >> 1)
		if s.txCum[mid+1] <= localTx {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= n {
		return 0, 0, false
	}
	return s.LoBlock + uint64(lo), localTx - s.txCum[lo], true
}

func (s *HistorySegment) readSlot(idx int) uint64 {
	o := s.slotsOff + idx*8
	return binary.LittleEndian.Uint64(s.dirMap[o : o+8])
}

func (s *HistorySegment) LookupHash(h42 uint64) HistSlice {
	h := h42 & H42Mask
	if !s.fuse.MayContainHash(h) {
		return HistSlice{}
	}
	b := bucketOf(h)
	wantSuf := h >> 18
	l, r := int(s.buckets[b]), int(s.buckets[b+1])
	for l < r {
		m := l + ((r - l) >> 1)
		sl := s.readSlot(m)
		suf := sl >> 40
		if suf < wantSuf {
			l = m + 1
		} else if suf > wantSuf {
			r = m
		} else {
			return decodeVal40From(s.arenaMap, sl&val40Mask)
		}
	}
	return HistSlice{}
}

type blockBatchState struct {
	out        []BlockTx
	maxBlocks  int
	seenBlocks int
	hasLast    bool
	lastBlock  uint64
	stopped    bool
}

func (b *blockBatchState) push(bt BlockTx) bool {
	if b.hasLast {
		if bt.BlockNum != b.lastBlock {
			if b.maxBlocks > 0 && b.seenBlocks >= b.maxBlocks {
				b.stopped = true
				return false
			}
			b.lastBlock = bt.BlockNum
			b.seenBlocks++
		}
	} else {
		b.hasLast = true
		b.lastBlock = bt.BlockNum
		b.seenBlocks = 1
	}
	b.out = append(b.out, bt)
	return true
}

func (s *HistorySegment) QueryClauseTxs(clauses [][]uint64, loBlk, hiBlk uint64, desc bool, out []BlockTx) []BlockTx {
	b := blockBatchState{out: out}
	s.queryClauseTxsBatch(clauses, loBlk, hiBlk, desc, &b)
	return b.out
}

func (s *HistorySegment) queryClauseTxsBatch(clauses [][]uint64, loBlk, hiBlk uint64, desc bool, batch *blockBatchState) {
	loTx, hiTx, ok := s.RangeTxBounds(loBlk, hiBlk)
	if !ok || len(clauses) == 0 || batch.stopped {
		return
	}
	mkOr := func(slicesIn []HistSlice, lo, hi uint32) *orCursor[uint32] {
		iters := make([]seekCursor[uint32], 0, len(slicesIn))
		for _, sl := range slicesIn {
			it := newHistIter(sl, lo, hi, desc)
			if _, has := it.curr(); has {
				iters = append(iters, it)
			}
		}
		return newOrCursor(iters, desc)
	}
	rawClauses := make([][]HistSlice, 0, len(clauses))
	for _, cl := range clauses {
		scl := make([]HistSlice, 0, len(cl))
		for _, h := range cl {
			if sl := s.LookupHash(h); !sl.isEmpty() {
				scl = append(scl, sl)
			}
		}
		if len(scl) == 0 {
			return
		}
		rawClauses = append(rawClauses, scl)
	}
	curBlk := -1
	var blkLo, blkHi uint32
	nBlks := s.NumBlocks()
	txCum := s.txCum
	loBlock := s.LoBlock
	emitTx := func(tx uint32) bool {
		if curBlk >= 0 {
			if tx >= blkLo && tx < blkHi {
				return batch.push(BlockTx{BlockNum: loBlock + uint64(curBlk), TxIndex: tx - blkLo})
			}
			if !desc {
				if nxt := curBlk + 1; nxt < nBlks && tx >= blkHi && tx < txCum[nxt+1] {
					curBlk = nxt
					blkLo = blkHi
					blkHi = txCum[nxt+1]
					return batch.push(BlockTx{BlockNum: loBlock + uint64(nxt), TxIndex: tx - blkLo})
				}
			} else if curBlk > 0 {
				if prv := curBlk - 1; tx < blkLo && tx >= txCum[prv] {
					curBlk = prv
					blkHi = blkLo
					blkLo = txCum[prv]
					return batch.push(BlockTx{BlockNum: loBlock + uint64(prv), TxIndex: tx - blkLo})
				}
			}
		}
		lo, hi := 0, nBlks
		if curBlk >= 0 {
			if !desc && tx >= blkHi {
				lo = curBlk + 1
			} else if desc && tx < blkLo {
				hi = curBlk
			}
		}
		for lo < hi {
			mid := lo + ((hi - lo) >> 1)
			if txCum[mid+1] <= tx {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo >= nBlks {
			return true
		}
		curBlk = lo
		blkLo = txCum[lo]
		blkHi = txCum[lo+1]
		return batch.push(BlockTx{BlockNum: loBlock + uint64(lo), TxIndex: tx - blkLo})
	}
	if len(rawClauses) == 1 && len(rawClauses[0]) == 1 {
		it := newHistIter(rawClauses[0][0], loTx, hiTx, desc)
		for tx, has := it.curr(); has; tx, has = it.advance() {
			if !emitTx(tx) {
				return
			}
		}
		return
	}
	var cursor *andCursor[uint32]
	if len(rawClauses) == 1 {
		oc := mkOr(rawClauses[0], loTx, hiTx)
		if oc == nil {
			return
		}
		cursor = newAndCursor([]*orCursor[uint32]{oc}, false)
	} else {
		lo, hi := loTx, hiTx
		nonempty := make([][]HistSlice, 0, len(rawClauses))
		for _, cl := range rawClauses {
			clLo, clHi := uint32(math.MaxUint32), uint32(0)
			kept := make([]HistSlice, 0, len(cl))
			for _, sl := range cl {
				if a, b, ok := sl.bounds(); ok && b >= lo && a <= hi {
					if a < clLo {
						clLo = a
					}
					if b > clHi {
						clHi = b
					}
					kept = append(kept, sl)
				}
			}
			if len(kept) == 0 {
				return
			}
			if clLo > lo {
				lo = clLo
			}
			if clHi < hi {
				hi = clHi
			}
			if lo > hi {
				return
			}
			nonempty = append(nonempty, kept)
		}
		type scoredClause struct {
			est uint64
			sls []HistSlice
		}
		scored := make([]scoredClause, 0, len(nonempty))
		for _, cl := range nonempty {
			var est uint64
			kept := cl[:0]
			for _, sl := range cl {
				if a, b, ok := sl.bounds(); ok && b >= lo && a <= hi {
					est += sl.estCountInRange(lo, hi)
					kept = append(kept, sl)
				}
			}
			if len(kept) == 0 || est == 0 {
				return
			}
			scored = append(scored, scoredClause{est: est, sls: kept})
		}
		slices.SortFunc(scored, func(a, b scoredClause) int {
			if a.est < b.est {
				return -1
			}
			if a.est > b.est {
				return 1
			}
			return 0
		})
		ors := make([]*orCursor[uint32], 0, len(scored))
		for _, sc := range scored {
			oc := mkOr(sc.sls, lo, hi)
			if oc == nil {
				return
			}
			ors = append(ors, oc)
		}
		cursor = newAndCursor(ors, true)
	}
	for {
		tx, has := cursor.next()
		if !has {
			return
		}
		if !emitTx(tx) {
			return
		}
	}
}

func RemoveSegmentFiles(dir string, id uint64) {
	name := segName(id)
	for _, ext := range []string{".dir", ".arena", ".fuse", ".blk", ".dir.tmp", ".arena.tmp", ".fuse.tmp", ".blk.tmp"} {
		_ = os.Remove(filepath.Join(dir, name+ext))
	}
}

// --- Shared SegWriters for Build & Zero-Decompression Merge ---

type segWriters struct {
	dir      string
	id       uint64
	aw       *crcWriter
	dw       *dirWriter
	sfw      *streamingFuseWriter
	bw       *crcWriter
	buckets  []uint64
	arenaOff uint64
	tmpVals  []uint32
	tmpHdrs  []byte
	tmpPay   []byte
}

func newSegWriters(dir string, id, lo, hi uint64, txCumLen, tracedBitsLen int, writeBlk bool) (*segWriters, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	name := segName(id)
	aw, err := newCRCWriter(filepath.Join(dir, name+".arena.tmp"), 1<<20)
	if err != nil {
		return nil, err
	}
	dw, err := newDirWriter(filepath.Join(dir, name+".dir.tmp"), txCumLen, tracedBitsLen)
	if err != nil {
		aw.closeAbort()
		RemoveSegmentFiles(dir, id)
		return nil, err
	}
	sfw, err := newStreamingFuseWriter(filepath.Join(dir, name+".fuse.tmp"))
	if err != nil {
		aw.closeAbort()
		dw.closeAbort()
		RemoveSegmentFiles(dir, id)
		return nil, err
	}
	var bw *crcWriter
	if writeBlk {
		bw, err = newCRCWriter(filepath.Join(dir, name+".blk.tmp"), 256*1024)
		if err != nil {
			aw.closeAbort()
			dw.closeAbort()
			sfw.closeAbort()
			RemoveSegmentFiles(dir, id)
			return nil, err
		}
		var hdr [blkHdrLen]byte
		copy(hdr[0:8], blkMagic)
		binary.LittleEndian.PutUint64(hdr[8:16], lo)
		binary.LittleEndian.PutUint64(hdr[16:24], hi)
		binary.LittleEndian.PutUint64(hdr[24:32], id)
		if err := bw.writeAll(hdr[:]); err != nil {
			bw.closeAbort()
			aw.closeAbort()
			dw.closeAbort()
			sfw.closeAbort()
			RemoveSegmentFiles(dir, id)
			return nil, err
		}
	}
	return &segWriters{
		dir:     dir,
		id:      id,
		aw:      aw,
		dw:      dw,
		sfw:     sfw,
		bw:      bw,
		buckets: make([]uint64, numBuckets+1),
	}, nil
}

func (w *segWriters) abort() {
	w.aw.closeAbort()
	w.dw.closeAbort()
	w.sfw.closeAbort()
	w.bw.closeAbort()
	RemoveSegmentFiles(w.dir, w.id)
}

func (w *segWriters) pushArenaSlot(h42, off uint64) error {
	return w.dw.pushSlot(((h42 >> 18) << 40) | arenaBit | (off & off39Mask))
}

func (w *segWriters) checkArenaOff() (uint64, error) {
	if w.arenaOff > off39Mask {
		return 0, fmt.Errorf("HIST0003: arena offset %d exceeds 39-bit limit", w.arenaOff)
	}
	return w.arenaOff, nil
}

func (w *segWriters) writeArenaFlat(h42 uint64, cnt uint32, pay []byte) error {
	off, err := w.checkArenaOff()
	if err != nil {
		return err
	}
	if err := w.aw.writeU32((uint32(len(pay)) << 16) | cnt); err != nil {
		return err
	}
	if err := w.aw.writeAll(pay); err != nil {
		return err
	}
	w.arenaOff += 4 + uint64(len(pay))
	return w.pushArenaSlot(h42, off)
}

func (w *segWriters) writeArenaChunked(h42 uint64, totalCount, lastTx, nChunks uint32, hdrs, payPrefix, payTail []byte) error {
	off, err := w.checkArenaOff()
	if err != nil {
		return err
	}
	if err := w.aw.writeU32(totalCount | chunkedBit); err != nil {
		return err
	}
	if err := w.aw.writeU32(lastTx); err != nil {
		return err
	}
	if err := w.aw.writeU32(nChunks); err != nil {
		return err
	}
	if err := w.aw.writeAll(hdrs); err != nil {
		return err
	}
	if len(payPrefix) > 0 {
		if err := w.aw.writeAll(payPrefix); err != nil {
			return err
		}
	}
	if len(payTail) > 0 {
		if err := w.aw.writeAll(payTail); err != nil {
			return err
		}
	}
	w.arenaOff += 12 + uint64(len(hdrs)+len(payPrefix)+len(payTail))
	return w.pushArenaSlot(h42, off)
}

func (w *segWriters) writeEntry(h42 uint64, vals []uint32) error {
	if len(vals) == 0 {
		return nil
	}
	hsuf := h42 >> 18
	if len(vals) == 1 {
		return w.dw.pushSlot((hsuf << 40) | uint64(vals[0]))
	}
	if len(vals) == 2 {
		d := vals[1] - vals[0]
		if d > 0 && d <= 127 {
			return w.dw.pushSlot((hsuf << 40) | (uint64(d) << 32) | uint64(vals[0]))
		}
	}
	if len(vals) <= SubblockLen {
		w.tmpPay = w.tmpPay[:0]
		w.tmpPay = putVarint(vals[0], w.tmpPay)
		for j := 1; j < len(vals); j++ {
			w.tmpPay = putVarint(vals[j]-vals[j-1], w.tmpPay)
		}
		return w.writeArenaFlat(h42, uint32(len(vals)), w.tmpPay)
	}
	w.tmpHdrs = w.tmpHdrs[:0]
	w.tmpPay = w.tmpPay[:0]
	var nChunks uint32
	for pos := 0; pos < len(vals); pos += SubblockLen {
		end := pos + SubblockLen
		if end > len(vals) {
			end = len(vals)
		}
		w.tmpHdrs, w.tmpPay = encodeChunkInto(vals[pos:end], 0, w.tmpHdrs, w.tmpPay)
		nChunks++
	}
	return w.writeArenaChunked(h42, uint32(len(vals)), vals[len(vals)-1], nChunks, w.tmpHdrs, nil, w.tmpPay)
}

func shiftTx(v, base uint32) (uint32, error) {
	if uint64(v)+uint64(base) > math.MaxUint32 {
		return 0, fmt.Errorf("HIST0003: shifted txNum overflow")
	}
	return v + base, nil
}

func (w *segWriters) copySliceShifted(h42 uint64, sl HistSlice, baseTx uint32) error {
	hsuf := h42 >> 18
	switch sl.kind {
	case sliceEmpty:
		return nil
	case sliceInline1:
		v, err := shiftTx(sl.tx0, baseTx)
		if err != nil {
			return err
		}
		return w.dw.pushSlot((hsuf << 40) | uint64(v))
	case sliceInline2:
		if sl.tx1 < sl.tx0 {
			return fmt.Errorf("HIST0003: corrupt Inline2 order")
		}
		d := sl.tx1 - sl.tx0
		a, err := shiftTx(sl.tx0, baseTx)
		if err != nil {
			return err
		}
		return w.dw.pushSlot((hsuf << 40) | (uint64(d) << 32) | uint64(a))
	case sliceFlat:
		if baseTx == 0 {
			return w.writeArenaFlat(h42, sl.totalCount, sl.payloads)
		}
		first, afterFirst := getVarint(sl.payloads, 0)
		sFirst, err := shiftTx(first, baseTx)
		if err != nil {
			return err
		}
		w.tmpPay = w.tmpPay[:0]
		w.tmpPay = putVarint(sFirst, w.tmpPay)
		w.tmpPay = append(w.tmpPay, sl.payloads[afterFirst:]...)
		return w.writeArenaFlat(h42, sl.totalCount, w.tmpPay)
	case sliceChunked:
		if baseTx == 0 {
			return w.writeArenaChunked(h42, sl.totalCount, sl.lastTx, uint32(sl.nChunks), sl.hdrs, sl.payloads, nil)
		}
		w.tmpHdrs = w.tmpHdrs[:0]
		for ci := 0; ci < sl.nChunks; ci++ {
			ch := readChunkHdr(sl.hdrs, ci)
			f, err := shiftTx(ch.firstTx, baseTx)
			if err != nil {
				return err
			}
			l, err := shiftTx(ch.lastTx, baseTx)
			if err != nil {
				return err
			}
			w.tmpHdrs = appendChunkHdr(w.tmpHdrs, ch.count, f, l, ch.endOff)
		}
		lastS, err := shiftTx(sl.lastTx, baseTx)
		if err != nil {
			return err
		}
		return w.writeArenaChunked(h42, sl.totalCount, lastS, uint32(sl.nChunks), w.tmpHdrs, sl.payloads, nil)
	default:
		return nil
	}
}

func (w *segWriters) appendSliceZeroCopy(h42 uint64, old HistSlice, addVals []uint32) error {
	if len(addVals) == 0 {
		return w.copySliceShifted(h42, old, 0)
	}
	switch old.kind {
	case sliceEmpty:
		return w.writeEntry(h42, addVals)
	case sliceInline1, sliceInline2:
		w.tmpVals = w.tmpVals[:0]
		w.tmpVals = append(w.tmpVals, old.tx0)
		if old.kind == sliceInline2 {
			w.tmpVals = append(w.tmpVals, old.tx1)
		}
		w.tmpVals = append(w.tmpVals, addVals...)
		return w.writeEntry(h42, w.tmpVals)
	case sliceFlat:
		tot := int(old.totalCount) + len(addVals)
		if tot <= SubblockLen {
			_, prev := flatFirstLast(old.totalCount, old.payloads)
			w.tmpPay = append(w.tmpPay[:0], old.payloads...)
			for _, t := range addVals {
				if t < prev {
					return fmt.Errorf("HIST0003: non-monotonic flat postings during merge")
				}
				w.tmpPay = putVarint(t-prev, w.tmpPay)
				prev = t
			}
			return w.writeArenaFlat(h42, uint32(tot), w.tmpPay)
		}
		w.tmpVals = w.tmpVals[:0]
		pos := 0
		var prev uint32
		for i := uint32(0); i < old.totalCount; i++ {
			var d uint32
			d, pos = getVarint(old.payloads, pos)
			prev += d
			w.tmpVals = append(w.tmpVals, prev)
		}
		w.tmpVals = append(w.tmpVals, addVals...)
		return w.writeEntry(h42, w.tmpVals)
	case sliceChunked:
		if old.nChunks == 0 {
			return fmt.Errorf("HIST0003: zero-chunk entry during merge")
		}
		lastIdx := old.nChunks - 1
		lastCh := readChunkHdr(old.hdrs, lastIdx)
		var fullChunks int
		var tailSlice []uint32
		if int(lastCh.count&chunkCntMask) == SubblockLen {
			fullChunks = old.nChunks
			tailSlice = addVals
		} else {
			var arr [SubblockLen]uint32
			nDec := decodeChunkArray(lastCh, chunkPayload(old.hdrs, old.payloads, lastIdx, lastCh), &arr)
			w.tmpVals = append(w.tmpVals[:0], arr[:nDec]...)
			w.tmpVals = append(w.tmpVals, addVals...)
			fullChunks = lastIdx
			tailSlice = w.tmpVals
		}
		var prefixPayEnd uint32
		if fullChunks > 0 {
			prefixPayEnd = readChunkHdr(old.hdrs, fullChunks-1).endOff
		}
		w.tmpHdrs = append(w.tmpHdrs[:0], old.hdrs[:fullChunks*16]...)
		w.tmpPay = w.tmpPay[:0]
		nNew := 0
		for pos := 0; pos < len(tailSlice); pos += SubblockLen {
			end := pos + SubblockLen
			if end > len(tailSlice) {
				end = len(tailSlice)
			}
			w.tmpHdrs, w.tmpPay = encodeChunkInto(tailSlice[pos:end], prefixPayEnd, w.tmpHdrs, w.tmpPay)
			nNew++
		}
		if uint64(old.totalCount)+uint64(len(addVals)) > uint64(cntMask) {
			return fmt.Errorf("HIST0003: posting count overflow")
		}
		return w.writeArenaChunked(
			h42,
			old.totalCount+uint32(len(addVals)),
			addVals[len(addVals)-1],
			uint32(fullChunks+nNew),
			w.tmpHdrs,
			old.payloads[:prefixPayEnd],
			w.tmpPay,
		)
	default:
		return nil
	}
}

func decodeSliceShiftedInto(sl HistSlice, baseTx uint32, out []uint32) []uint32 {
	switch sl.kind {
	case sliceInline1:
		return append(out, sl.tx0+baseTx)
	case sliceInline2:
		return append(out, sl.tx0+baseTx, sl.tx1+baseTx)
	case sliceFlat:
		pos := 0
		var prev uint32
		for i := uint32(0); i < sl.totalCount; i++ {
			var d uint32
			d, pos = getVarint(sl.payloads, pos)
			prev += d
			out = append(out, prev+baseTx)
		}
		return out
	case sliceChunked:
		var tmp [SubblockLen]uint32
		for ci := 0; ci < sl.nChunks; ci++ {
			ch := readChunkHdr(sl.hdrs, ci)
			cnt := decodeChunkArray(ch, chunkPayload(sl.hdrs, sl.payloads, ci, ch), &tmp)
			for i := 0; i < cnt; i++ {
				out = append(out, tmp[i]+baseTx)
			}
		}
		return out
	default:
		return out
	}
}

func (w *segWriters) commit(loBlock, hiBlock uint64, flags uint32, hiHash [32]byte, txCum []uint32, tracedBits []byte) (*HistorySegment, error) {
	w.buckets[numBuckets] = w.dw.slotCount
	if err := checkFailPoint("seg.write"); err != nil {
		w.abort()
		return nil, err
	}
	if err := w.aw.finish(); err != nil {
		w.abort()
		return nil, err
	}
	if err := w.dw.finish(loBlock, hiBlock, flags, hiHash, txCum, tracedBits, w.buckets); err != nil {
		w.abort()
		return nil, err
	}
	if err := w.sfw.finish(); err != nil {
		w.abort()
		return nil, err
	}
	hasBlk := w.bw != nil
	if hasBlk {
		if err := w.bw.finish(); err != nil {
			w.abort()
			return nil, err
		}
	}
	name := segName(w.id)
	if w.arenaOff >= (512 << 20) {
		_ = dropFileCache(filepath.Join(w.dir, name+".arena.tmp"))
		_ = dropFileCache(filepath.Join(w.dir, name+".dir.tmp"))
	}
	exts := []string{".arena", ".fuse", ".dir"}
	if hasBlk {
		exts = append(exts, ".blk")
	}
	for _, ext := range exts {
		if err := os.Rename(filepath.Join(w.dir, name+ext+".tmp"), filepath.Join(w.dir, name+ext)); err != nil {
			RemoveSegmentFiles(w.dir, w.id)
			return nil, err
		}
	}
	if err := syncDir(w.dir); err != nil {
		RemoveSegmentFiles(w.dir, w.id)
		return nil, err
	}
	seg, err := openHistorySegmentInner(w.dir, w.id, hasBlk, false)
	if err != nil {
		RemoveSegmentFiles(w.dir, w.id)
		return nil, err
	}
	return seg, nil
}

type kvPair struct {
	h42 uint64
	tx  uint32
}

// BuildSegmentFromBlocks builds one immutable HIST0003 (+ optional MIPB0001) segment from TipBlocks.
func BuildSegmentFromBlocks(dir string, id uint64, blocks []*TipBlock, writeBlk bool) (*HistorySegment, error) {
	return BuildSegmentFromBlocksWithFlags(dir, id, blocks, writeBlk, 0)
}

// BuildSegmentFromBlocksWithFlags builds one immutable HIST0003 segment with explicit capability flags.
func BuildSegmentFromBlocksWithFlags(dir string, id uint64, blocks []*TipBlock, writeBlk bool, extraFlags uint32) (*HistorySegment, error) {
	if len(blocks) == 0 {
		return nil, fmt.Errorf("mip16index: cannot build empty segment")
	}
	lo, hi, n := blocks[0].Ref.Number, blocks[len(blocks)-1].Ref.Number, len(blocks)
	if hi-lo+1 != uint64(n) {
		return nil, fmt.Errorf("mip16index: non-contiguous blocks in segment build")
	}
	hiHash := blocks[n-1].Ref.Hash
	txCum := make([]uint32, n+1)
	tracedBits := make([]byte, (n+7)/8)
	var totalTxs uint64
	var shardPairs [FuseNumShards][]kvPair
	for i, blk := range blocks {
		base := uint32(totalTxs)
		totalTxs += uint64(blk.TxCount)
		if totalTxs > math.MaxUint32 {
			return nil, fmt.Errorf("mip16index: segment total_txs exceeds uint32")
		}
		txCum[i+1] = uint32(totalTxs)
		if blk.HasTraces {
			tracedBits[i>>3] |= 1 << uint(i&7)
		}
		for _, p := range blk.Postings {
			h42 := p & H42Mask
			tx := base + uint32(p>>42)
			shardPairs[h42&0xff] = append(shardPairs[h42&0xff], kvPair{h42: h42, tx: tx})
		}
	}
	flags := extraFlags &^ HistFlagHasBlk
	if writeBlk {
		flags |= HistFlagHasBlk
	}
	w, err := newSegWriters(dir, id, lo, hi, len(txCum), len(tracedBits), writeBlk)
	if err != nil {
		return nil, err
	}
	if writeBlk {
		var rec [brefRecLen]byte
		for _, blk := range blocks {
			copy(rec[0:32], blk.Ref.Hash[:])
			copy(rec[32:64], blk.Ref.ParentHash[:])
			copy(rec[64:84], blk.Ref.Miner[:])
			binary.LittleEndian.PutUint64(rec[84:92], blk.Ref.Timestamp)
			if err := w.bw.writeAll(rec[:]); err != nil {
				w.abort()
				return nil, err
			}
		}
	}
	inBuckets := make([][]kvPair, innerBuckets)
	var vals []uint32
	for outer := 0; outer < FuseNumShards; outer++ {
		pairs := shardPairs[outer]
		shardPairs[outer] = nil
		slices.SortFunc(pairs, func(a, b kvPair) int {
			if a.h42 != b.h42 {
				if a.h42 < b.h42 {
					return -1
				}
				return 1
			}
			if a.tx < b.tx {
				return -1
			}
			if a.tx > b.tx {
				return 1
			}
			return 0
		})
		shardKeys := make([]uint64, 0, len(pairs))
		prevH := uint64(math.MaxUint64)
		var prevPair kvPair
		for idx, p := range pairs {
			if idx > 0 && p == prevPair {
				continue
			}
			prevPair = p
			if p.h42 != prevH {
				shardKeys = append(shardKeys, p.h42)
				prevH = p.h42
			}
			ib := int((p.h42 >> 8) & 0x3ff)
			inBuckets[ib] = append(inBuckets[ib], p)
		}
		if err := w.sfw.pushShard(outer, shardKeys); err != nil {
			w.abort()
			return nil, err
		}
		for inner := 0; inner < innerBuckets; inner++ {
			w.buckets[(outer<<10)|inner] = w.dw.slotCount
			entries := inBuckets[inner]
			for i := 0; i < len(entries); {
				h42 := entries[i].h42
				vals = vals[:0]
				for i < len(entries) && entries[i].h42 == h42 {
					vals = append(vals, entries[i].tx)
					i++
				}
				if err := w.writeEntry(h42, vals); err != nil {
					w.abort()
					return nil, err
				}
			}
			inBuckets[inner] = inBuckets[inner][:0]
		}
	}
	return w.commit(lo, hi, flags, hiHash, txCum, tracedBits)
}

// MergeSegments performs a 1-pass zero-decompression N-way merge of contiguous segments.
func MergeSegments(dir string, id uint64, segs []*HistorySegment) (*HistorySegment, error) {
	if len(segs) == 0 {
		return nil, fmt.Errorf("mip16index: cannot merge empty segment list")
	}
	lo, hi, segFlags := segs[0].LoBlock, segs[len(segs)-1].HiBlock, segs[0].Flags
	for _, s := range segs[1:] {
		if s.Flags != segFlags {
			return nil, fmt.Errorf("mip16index: cannot merge segments with different flags")
		}
	}
	hiHash := segs[len(segs)-1].HiHash
	nBlks := int(hi-lo) + 1
	writeBlk := true
	for _, s := range segs {
		if len(s.blkMap) == 0 {
			writeBlk = false
			break
		}
	}
	outFlags := segFlags &^ HistFlagHasBlk
	if writeBlk {
		outFlags |= HistFlagHasBlk
	}

	txCum := make([]uint32, 0, nBlks+1)
	txCum = append(txCum, 0)
	tracedBits := make([]byte, (nBlks+7)/8)
	segBases := make([]uint32, len(segs))
	var txBase uint64
	blkOff := 0
	expectLo := lo
	for idx, seg := range segs {
		if seg.LoBlock != expectLo {
			return nil, fmt.Errorf("mip16index: merge non-contiguous segment %d != %d", seg.LoBlock, expectLo)
		}
		segBases[idx] = uint32(txBase)
		sn := seg.NumBlocks()
		for i := 0; i < sn; i++ {
			if seg.IsBlockTraced(seg.LoBlock + uint64(i)) {
				gi := blkOff + i
				tracedBits[gi>>3] |= 1 << uint(gi&7)
			}
			c := txBase + uint64(seg.txCum[i+1])
			if c > math.MaxUint32 {
				return nil, fmt.Errorf("mip16index: merged total_txs exceeds uint32")
			}
			txCum = append(txCum, uint32(c))
		}
		txBase += uint64(seg.TotalTxs)
		blkOff += sn
		expectLo = seg.HiBlock + 1
	}

	w, err := newSegWriters(dir, id, lo, hi, len(txCum), len(tracedBits), writeBlk)
	if err != nil {
		return nil, err
	}
	if writeBlk {
		for _, seg := range segs {
			if err := verifyFooterCRC(seg.blkMap, segName(seg.ID)+".blk"); err != nil {
				w.abort()
				return nil, err
			}
			if err := w.bw.writeAll(seg.blkMap[blkHdrLen : blkHdrLen+seg.NumBlocks()*brefRecLen]); err != nil {
				w.abort()
				return nil, err
			}
		}
	}

	k := len(segs)
	dirMaps := make([][]byte, k)
	arenaMaps := make([][]byte, k)
	unmapAll := func() {
		for j := 0; j < k; j++ {
			munmapSlice(dirMaps[j])
			munmapSlice(arenaMaps[j])
		}
	}
	for j, seg := range segs {
		dm, derr := mmapRO(seg.DirPath)
		if derr != nil {
			unmapAll()
			w.abort()
			return nil, derr
		}
		am, aerr := mmapRO(seg.ArenaPath)
		if aerr != nil {
			munmapSlice(dm)
			unmapAll()
			w.abort()
			return nil, aerr
		}
		if len(dm) != len(seg.dirMap) || len(am) != len(seg.arenaMap) {
			munmapSlice(dm)
			munmapSlice(am)
			unmapAll()
			w.abort()
			return nil, fmt.Errorf("mip16index: %s size changed during merge", segName(seg.ID))
		}
		adviseSlice(dm, madvSequential)
		adviseSlice(am, madvSequential)
		dirMaps[j] = dm
		arenaMaps[j] = am
	}

	type curRange struct{ pos, end int }
	curs := make([]curRange, k)
	dirCRC := make([]uint32, k)
	arenaCRC := make([]uint32, k)
	lastDirDrop := make([]int, k)
	lastArenaDrop := make([]int, k)
	curArenaOff := make([]int, k)
	for j := 0; j < k; j++ {
		dirCRC[j] = CRC32CUpdate(0, dirMaps[j][:segs[j].slotsOff])
		lastDirDrop[j] = segs[j].slotsOff
	}
	var tmpAdd []uint32
	hits := make([]int, 0, k)

	readInSlot := func(j, idx int) uint64 {
		o := segs[j].slotsOff + idx*8
		return binary.LittleEndian.Uint64(dirMaps[j][o : o+8])
	}
	takeSlice := func(j int) HistSlice {
		val40 := readInSlot(j, curs[j].pos) & val40Mask
		if (val40 & arenaBit) != 0 {
			curArenaOff[j] = int(val40 & off39Mask)
		}
		curs[j].pos++
		return decodeVal40From(arenaMaps[j], val40)
	}

	for outer := 0; outer < FuseNumShards; outer++ {
		var shardKeys []uint64
		for inner := 0; inner < innerBuckets; inner++ {
			b := (outer << 10) | inner
			w.buckets[b] = w.dw.slotCount
			for j := 0; j < k; j++ {
				curs[j] = curRange{pos: int(segs[j].buckets[b]), end: int(segs[j].buckets[b+1])}
			}
			for {
				minSuf := uint64(math.MaxUint64)
				hits = hits[:0]
				for j := 0; j < k; j++ {
					if curs[j].pos < curs[j].end {
						suf := readInSlot(j, curs[j].pos) >> 40
						if suf < minSuf {
							minSuf = suf
							hits = hits[:0]
							hits = append(hits, j)
						} else if suf == minSuf {
							hits = append(hits, j)
						}
					}
				}
				if len(hits) == 0 {
					break
				}
				h42 := h42Of(b, minSuf)
				shardKeys = append(shardKeys, h42)
				if len(hits) == 1 {
					j := hits[0]
					if err := w.copySliceShifted(h42, takeSlice(j), segBases[j]); err != nil {
						unmapAll()
						w.abort()
						return nil, err
					}
				} else {
					var sl0 HistSlice
					hasZC := hits[0] == 0
					startIdx := 0
					if hasZC {
						sl0 = takeSlice(0)
						startIdx = 1
					}
					tmpAdd = tmpAdd[:0]
					for _, j := range hits[startIdx:] {
						tmpAdd = decodeSliceShiftedInto(takeSlice(j), segBases[j], tmpAdd)
					}
					var err error
					if hasZC {
						err = w.appendSliceZeroCopy(h42, sl0, tmpAdd)
					} else {
						err = w.writeEntry(h42, tmpAdd)
					}
					if err != nil {
						unmapAll()
						w.abort()
						return nil, err
					}
				}
			}
		}
		if err := w.sfw.pushShard(outer, shardKeys); err != nil {
			unmapAll()
			w.abort()
			return nil, err
		}
		if (outer & 3) == 3 {
			nextB := (outer + 1) << 10
			if nextB > numBuckets {
				nextB = numBuckets
			}
			for j := 0; j < k; j++ {
				dm := dirMaps[j]
				dEnd := segs[j].slotsOff + int(segs[j].buckets[nextB])*8
				if maxD := len(dm) - 8; dEnd > maxD {
					dEnd = maxD
				}
				if dEnd > lastDirDrop[j]+(1<<20) {
					dirCRC[j] = CRC32CUpdate(dirCRC[j], dm[lastDirDrop[j]:dEnd])
					adviseDontNeedSlice(dm[lastDirDrop[j]:dEnd])
					lastDirDrop[j] = dEnd
				}
				am := arenaMaps[j]
				aEnd := curArenaOff[j]
				if maxA := len(am) - 8; aEnd > maxA {
					aEnd = maxA
				}
				if aEnd > lastArenaDrop[j]+(4<<20) {
					arenaCRC[j] = CRC32CUpdate(arenaCRC[j], am[lastArenaDrop[j]:aEnd])
					adviseDontNeedSlice(am[lastArenaDrop[j]:aEnd])
					lastArenaDrop[j] = aEnd
				}
			}
		}
	}
	for j := 0; j < k; j++ {
		if err := verifyTailCRC(dirMaps[j], dirCRC[j], lastDirDrop[j], segName(segs[j].ID)+".dir"); err != nil {
			unmapAll()
			w.abort()
			return nil, err
		}
		if err := verifyTailCRC(arenaMaps[j], arenaCRC[j], lastArenaDrop[j], segName(segs[j].ID)+".arena"); err != nil {
			unmapAll()
			w.abort()
			return nil, err
		}
	}
	unmapAll()
	return w.commit(lo, hi, outFlags, hiHash, txCum, tracedBits)
}

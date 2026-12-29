package mip16index

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	manifestMagic       = "HMAN0002"
	manifestHdrLen      = 32
	manifestFooterLen   = 8
	maxManifestSegments = 65536

	DefaultSealBlocks        = 128
	DefaultUnfinalizedWindow = 64
	DefaultMaxSegBytes       = uint64(16) << 30 // 16 GiB frozen segment cap
	DefaultMaxSegTxs         = uint64(math.MaxUint32)
	DefaultCompactFanin      = 4
)

type Manifest struct {
	NextGen uint64
	LiveGen uint64
	SegGens []uint64
}

type manifestCommitKind int

const (
	manifestDurable manifestCommitKind = iota
	manifestRenamedDirDirty
	manifestFailedBeforeRename
)

type manifestCommit struct {
	kind manifestCommitKind
	err  error
}

func (m Manifest) encode() []byte {
	buf := make([]byte, manifestHdrLen+len(m.SegGens)*8+manifestFooterLen)
	copy(buf[0:8], manifestMagic)
	binary.LittleEndian.PutUint64(buf[8:16], m.NextGen)
	binary.LittleEndian.PutUint64(buf[16:24], m.LiveGen)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(len(m.SegGens)))
	binary.LittleEndian.PutUint32(buf[28:32], 0)
	for i, g := range m.SegGens {
		off := manifestHdrLen + i*8
		binary.LittleEndian.PutUint64(buf[off:off+8], g)
	}
	bodyEnd := len(buf) - manifestFooterLen
	binary.LittleEndian.PutUint32(buf[bodyEnd:bodyEnd+4], CRC32C(buf[:bodyEnd]))
	copy(buf[bodyEnd+4:], footerMagic)
	return buf
}

func parseManifest(raw []byte) (Manifest, error) {
	if len(raw) < manifestHdrLen+manifestFooterLen || string(raw[0:8]) != manifestMagic {
		return Manifest{}, fmt.Errorf("mip16index: bad HMAN0002 magic")
	}
	if err := verifyFooterCRC(raw, "MANIFEST"); err != nil {
		return Manifest{}, err
	}
	nextGen := binary.LittleEndian.Uint64(raw[8:16])
	liveGen := binary.LittleEndian.Uint64(raw[16:24])
	segCount := int(binary.LittleEndian.Uint32(raw[24:28]))
	reserved := binary.LittleEndian.Uint32(raw[28:32])
	if reserved != 0 || segCount > maxManifestSegments || len(raw) != manifestHdrLen+segCount*8+manifestFooterLen {
		return Manifest{}, fmt.Errorf("mip16index: corrupt MANIFEST length")
	}
	if nextGen == 0 || (liveGen > 0 && liveGen >= nextGen) {
		return Manifest{}, fmt.Errorf("mip16index: invalid MANIFEST generation counters")
	}
	seen := make(map[uint64]struct{}, segCount+1)
	if liveGen > 0 {
		seen[liveGen] = struct{}{}
	}
	gens := make([]uint64, segCount)
	for i := 0; i < segCount; i++ {
		off := manifestHdrLen + i*8
		g := binary.LittleEndian.Uint64(raw[off : off+8])
		if g == 0 || g >= nextGen {
			return Manifest{}, fmt.Errorf("mip16index: invalid MANIFEST segment id %d", g)
		}
		if _, dup := seen[g]; dup {
			return Manifest{}, fmt.Errorf("mip16index: duplicate MANIFEST generation %d", g)
		}
		seen[g] = struct{}{}
		gens[i] = g
	}
	return Manifest{NextGen: nextGen, LiveGen: liveGen, SegGens: gens}, nil
}

func loadManifest(dir string) (Manifest, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "MANIFEST"))
	if err != nil {
		if os.IsNotExist(err) {
			return Manifest{NextGen: 1}, false, nil
		}
		return Manifest{}, false, err
	}
	m, err := parseManifest(raw)
	if err != nil {
		return Manifest{}, false, err
	}
	return m, true, nil
}

func (m Manifest) saveAtomic(dir string) manifestCommit {
	tmp := filepath.Join(dir, "MANIFEST.tmp")
	dst := filepath.Join(dir, "MANIFEST")
	data := m.encode()
	if err := checkFailPoint("manifest.write"); err != nil {
		return manifestCommit{kind: manifestFailedBeforeRename, err: err}
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return manifestCommit{kind: manifestFailedBeforeRename, err: err}
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return manifestCommit{kind: manifestFailedBeforeRename, err: err}
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return manifestCommit{kind: manifestFailedBeforeRename, err: err}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return manifestCommit{kind: manifestFailedBeforeRename, err: err}
	}
	if err := checkFailPoint("manifest.rename"); err != nil {
		_ = os.Remove(tmp)
		return manifestCommit{kind: manifestFailedBeforeRename, err: err}
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return manifestCommit{kind: manifestFailedBeforeRename, err: err}
	}
	if err := checkFailPoint("manifest.syncdir"); err != nil {
		return manifestCommit{kind: manifestRenamedDirDirty, err: err}
	}
	if err := syncDir(dir); err != nil {
		return manifestCommit{kind: manifestRenamedDirDirty, err: err}
	}
	return manifestCommit{kind: manifestDurable}
}

type genRef struct {
	isLive bool
	id     uint64
}

func removeGen(dir string, ref genRef) {
	if ref.isLive {
		_ = os.Remove(liveLogPath(dir, ref.id))
	} else {
		RemoveSegmentFiles(dir, ref.id)
	}
}

func removeGens(dir string, refs []genRef) {
	for _, r := range refs {
		removeGen(dir, r)
	}
}

func parseRecognizedGen(name string) (bool, uint64, bool) {
	if strings.HasPrefix(name, "seg.") {
		rest := name[len("seg."):]
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 {
			return false, 0, false
		}
		id, err := strconv.ParseUint(rest[:dot], 10, 64)
		if err != nil {
			return false, 0, false
		}
		switch rest[dot+1:] {
		case "dir", "arena", "fuse", "blk", "dir.tmp", "arena.tmp", "fuse.tmp", "blk.tmp":
			return false, id, true
		}
		return false, 0, false
	}
	if strings.HasPrefix(name, "live.") && strings.HasSuffix(name, ".log") {
		numStr := name[len("live.") : len(name)-len(".log")]
		id, err := strconv.ParseUint(numStr, 10, 64)
		if err == nil {
			return true, id, true
		}
	}
	return false, 0, false
}

func gcOrphans(dir string, liveGen uint64, segGens []uint64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keepSegs := make(map[uint64]struct{}, len(segGens))
	for _, g := range segGens {
		keepSegs[g] = struct{}{}
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == "MANIFEST.tmp" {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		isLive, id, ok := parseRecognizedGen(name)
		if !ok {
			continue
		}
		keep := false
		if isLive {
			keep = liveGen > 0 && id == liveGen
		} else {
			_, inSet := keepSegs[id]
			keep = inSet && !strings.HasSuffix(name, ".tmp")
		}
		if !keep {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func sizeBand(bytesVal, maxSegBytes uint64) uint8 {
	if bytesVal >= maxSegBytes {
		return math.MaxUint8
	}
	m := bytesVal >> 20
	if m < 1 {
		m = 1
	}
	log2 := uint32(63 - bits.LeadingZeros64(m))
	if log2 <= 2 {
		return 0
	}
	return uint8((log2 - 2) >> 1)
}

func pickCompactGroup(segs []*HistorySegment, maxSegBytes, maxSegTxs uint64, fanin int) (int, []*HistorySegment, bool) {
	if fanin < 2 {
		fanin = 2
	}
	// 1. Universal absorption: absorb small segment(s) strictly left of a >=2x larger unfrozen segment.
	for i := 0; i+1 < len(segs); i++ {
		if segs[i].Flags != segs[i+1].Flags {
			continue
		}
		flags := segs[i].Flags
		a := segs[i].TotalBytes()
		b := segs[i+1].TotalBytes()
		if a*2 < b && b < maxSegBytes {
			l := i
			sumB := a + b
			sumT := uint64(segs[i].TotalTxs) + uint64(segs[i+1].TotalTxs)
			if sumB > maxSegBytes || sumT > maxSegTxs {
				continue
			}
			for l > 0 && (i+2-l) < fanin {
				if segs[l-1].Flags != flags {
					break
				}
				pb := segs[l-1].TotalBytes()
				pt := uint64(segs[l-1].TotalTxs)
				if pb*2 < b && sumB+pb <= maxSegBytes && sumT+pt <= maxSegTxs {
					l--
					sumB += pb
					sumT += pt
				} else {
					break
				}
			}
			return l, segs[l : i+2], true
		}
	}
	// 2. Same-band fan-in compaction.
	if len(segs) < fanin {
		return 0, nil, false
	}
	for i := 0; i+fanin <= len(segs); i++ {
		band := sizeBand(segs[i].TotalBytes(), maxSegBytes)
		flags := segs[i].Flags
		if band == math.MaxUint8 {
			continue
		}
		same := true
		for j := i; j < i+fanin; j++ {
			if segs[j].Flags != flags || sizeBand(segs[j].TotalBytes(), maxSegBytes) != band {
				same = false
				break
			}
		}
		if !same {
			continue
		}
		for k := fanin; k >= 2; k-- {
			var sumB, sumT uint64
			for j := i; j < i+k; j++ {
				sumB += segs[j].TotalBytes()
				sumT += uint64(segs[j].TotalTxs)
			}
			if sumB <= maxSegBytes && sumT <= maxSegTxs {
				return i, segs[i : i+k], true
			}
		}
	}
	return 0, nil, false
}

// BlockTx is a canonical (blockNum, txIndex) coordinate returned by queries.
type BlockTx struct {
	BlockNum uint64
	TxIndex  uint32
}

// Config controls tier sealing, compaction fan-in, and hard per-segment bounds.
type Config struct {
	SealBlocks        int
	UnfinalizedWindow int
	MaxSegBytes       uint64
	MaxSegTxs         uint64
	CompactFanin      int
	WriteBlk          bool
}

func DefaultConfig() Config {
	return Config{
		SealBlocks:        DefaultSealBlocks,
		UnfinalizedWindow: DefaultUnfinalizedWindow,
		MaxSegBytes:       DefaultMaxSegBytes,
		MaxSegTxs:         DefaultMaxSegTxs,
		CompactFanin:      DefaultCompactFanin,
		WriteBlk:          true,
	}
}

func (c Config) normalized() Config {
	if c.MaxSegBytes == 0 {
		c.MaxSegBytes = DefaultMaxSegBytes
	}
	if c.MaxSegTxs == 0 {
		c.MaxSegTxs = DefaultMaxSegTxs
	}
	if c.CompactFanin < 2 {
		c.CompactFanin = DefaultCompactFanin
	}
	return c
}

func readAnchor(dir string) (uint64, [32]byte, bool, error) {
	var hash [32]byte
	raw, err := os.ReadFile(filepath.Join(dir, "anchor.json"))
	if os.IsNotExist(err) {
		return 0, hash, false, nil
	}
	if err != nil {
		return 0, hash, false, err
	}
	body, prefix := strings.CutPrefix(strings.TrimSpace(string(raw)), `{"block":`)
	body, suffix := strings.CutSuffix(body, `"}`)
	height, digest, sep := strings.Cut(body, `,"hash":"0x`)
	block, err := strconv.ParseUint(height, 10, 64)
	if !prefix || !suffix || !sep || err != nil || len(height) > 1 && height[0] == '0' || len(digest) != 2*len(hash) {
		return 0, hash, false, errors.New("mip16index: invalid anchor.json")
	}
	if _, err := hex.Decode(hash[:], []byte(digest)); err != nil {
		return 0, hash, false, fmt.Errorf("mip16index: invalid anchor.json: %w", err)
	}
	return block, hash, true, nil
}

func saveAnchor(dir string, block uint64, hash [32]byte) error {
	tmp := filepath.Join(dir, "anchor.json.tmp")
	dst := filepath.Join(dir, "anchor.json")
	body := fmt.Sprintf("{\"block\":%d,\"hash\":\"0x%s\"}", block, hex.EncodeToString(hash[:]))
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(body); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

func clearAnchor(dir string) {
	removed := false
	for _, name := range []string{"anchor.json", "anchor.json.tmp"} {
		if err := os.Remove(filepath.Join(dir, name)); err == nil {
			removed = true
		}
	}
	if removed {
		_ = syncDir(dir)
	}
}

// ClausePlanFunc returns per-segment CNF clauses for a segment's capability flags and trace coverage.
type ClausePlanFunc func(flags uint32, allTraced bool) ([][]uint64, bool)

// Engine manages the single-commit HMAN0002 + HIST0003 + LVWL0003 + MIPB0001 index.
type Engine struct {
	mu               sync.RWMutex
	dir              string
	startBlock       uint64
	cfg              Config
	nextGen          uint64
	liveGen          uint64
	segs             []*HistorySegment
	live             *LiveRam
	liveFile         *os.File
	liveLen          int64
	liveTailTorn     bool
	manifestDirDirty bool
	pendingGCGens    []genRef
	hasAnchor        bool
	anchorBlock      uint64
	anchorHash       [32]byte
	lock             *dirLock
}

func detectExistingStart(dir string, defaultStart uint64) (uint64, error) {
	m, exists, err := loadManifest(dir)
	if err != nil {
		return 0, err
	}
	if !exists {
		return defaultStart, nil
	}
	if len(m.SegGens) > 0 {
		seg, err := OpenHistorySegmentUnverified(dir, m.SegGens[0])
		if err != nil {
			return 0, err
		}
		lo := seg.LoBlock
		seg.Close()
		return lo, nil
	}
	if m.LiveGen > 0 {
		raw, err := os.ReadFile(liveLogPath(dir, m.LiveGen))
		if err == nil && len(raw) >= walHeaderLen && string(raw[0:8]) == walMagic {
			return binary.LittleEndian.Uint64(raw[8:16]), nil
		}
	}
	return defaultStart, nil
}

func Open(dir string, startBlock uint64, cfg Config) (*Engine, bool, error) {
	return openWithMode(dir, startBlock, cfg.normalized(), true)
}

// OpenReadOnly opens an existing index without creating files, locking, syncing, or running GC.
func OpenReadOnly(dir string, cfg Config) (*Engine, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		eng, _, err := openWithMode(dir, 0, cfg.normalized(), false)
		if err == nil {
			return eng, nil
		}
		if errors.Is(err, os.ErrNotExist) {
			lastErr = err
			time.Sleep(5 * time.Millisecond)
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

func openWithMode(dir string, startBlock uint64, cfg Config, writable bool) (*Engine, bool, error) {
	var lk *dirLock
	if writable {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, false, err
		}
		var err error
		lk, err = acquireDirLock(filepath.Join(dir, ".lock"))
		if err != nil {
			return nil, false, err
		}
	}
	ab, ah, hasAnc, err := readAnchor(dir)
	if err != nil {
		lk.Close()
		return nil, false, err
	}
	actualStart, err := detectExistingStart(dir, startBlock)
	if err != nil {
		lk.Close()
		return nil, false, err
	}
	m, _, err := loadManifest(dir)
	if err != nil {
		lk.Close()
		return nil, false, err
	}
	segs := make([]*HistorySegment, 0, len(m.SegGens))
	closeSegs := func() {
		for _, s := range segs {
			s.Close()
		}
	}
	expectLo := actualStart
	var prevHash [32]byte
	hasPrevHash := actualStart == 0
	if actualStart > 0 && hasAnc && ab == actualStart-1 {
		prevHash, hasPrevHash = ah, true
	}
	seenHashed := false
	var boundary uint64
	hasBoundary := false
	for _, g := range m.SegGens {
		seg, serr := OpenHistorySegment(dir, g, false)
		if serr != nil {
			closeSegs()
			lk.Close()
			return nil, false, serr
		}
		zeroHash := seg.HiHash == [32]byte{}
		if zeroHash {
			if seenHashed {
				seg.Close()
				closeSegs()
				lk.Close()
				return nil, false, fmt.Errorf("mip16index: MANIFEST has hashless %s after hashed segment", segName(g))
			}
		} else {
			seenHashed = true
		}
		if seg.LoBlock != expectLo {
			seg.Close()
			closeSegs()
			lk.Close()
			return nil, false, fmt.Errorf("mip16index: MANIFEST gap/overlap expected %d got %s (%d..=%d)", expectLo, segName(g), seg.LoBlock, seg.HiBlock)
		}
		if hasPrevHash {
			if firstRef, ok := seg.BlockRefAt(seg.LoBlock); ok && firstRef.ParentHash != prevHash {
				seg.Close()
				closeSegs()
				lk.Close()
				return nil, false, fmt.Errorf("mip16index: MANIFEST chain mismatch at block %d", seg.LoBlock)
			}
		}
		if !zeroHash {
			prevHash = seg.HiHash
			hasPrevHash = true
		} else {
			boundary, hasBoundary = seg.HiBlock, true
			prevHash, hasPrevHash = ah, hasAnc && ab == boundary
		}
		expectLo = seg.HiBlock + 1
		segs = append(segs, seg)
	}
	if hasAnc && hasBoundary && ab != boundary {
		closeSegs()
		lk.Close()
		return nil, false, errors.New("mip16index: anchor does not match the snapshot boundary")
	}

	var live *LiveRam
	var liveFile *os.File
	var liveLen int64
	var torn bool
	if m.LiveGen > 0 {
		live, liveFile, liveLen, torn, err = openAndReplayLiveLog(liveLogPath(dir, m.LiveGen), expectLo, prevHash, hasPrevHash, writable)
		if err != nil {
			closeSegs()
			lk.Close()
			return nil, false, err
		}
	} else {
		live = newLiveRam()
	}

	if writable {
		if err := syncDir(dir); err != nil {
			if liveFile != nil {
				liveFile.Close()
			}
			closeSegs()
			lk.Close()
			return nil, false, err
		}
		gcOrphans(dir, m.LiveGen, m.SegGens)
	}
	return &Engine{
		dir:          dir,
		startBlock:   actualStart,
		cfg:          cfg,
		nextGen:      m.NextGen,
		liveGen:      m.LiveGen,
		segs:         segs,
		live:         live,
		liveFile:     liveFile,
		liveLen:      liveLen,
		liveTailTorn: torn,
		hasAnchor:    hasAnc,
		anchorBlock:  ab,
		anchorHash:   ah,
		lock:         lk,
	}, torn, nil
}

func (e *Engine) SetStartBlockIfEmpty(start uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.segs) == 0 && len(e.live.blocks) == 0 {
		e.startBlock = start
	}
}

func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.liveFile != nil {
		_ = e.liveFile.Close()
		e.liveFile = nil
	}
	for _, s := range e.segs {
		s.Close()
	}
	e.segs = nil
	e.lock.Close()
	e.lock = nil
	return nil
}

func (e *Engine) requireWritableLocked() error {
	if e.lock == nil {
		return fmt.Errorf("mip16index: cannot mutate read-only Engine")
	}
	return nil
}

func (e *Engine) segNextLoLocked() uint64 {
	if len(e.segs) == 0 {
		return e.startBlock
	}
	return e.segs[len(e.segs)-1].HiBlock + 1
}

func (e *Engine) syncedHiLocked() (uint64, bool) {
	if hi, ok := e.live.hiBlock(); ok {
		return hi, true
	}
	if len(e.segs) > 0 {
		return e.segs[len(e.segs)-1].HiBlock, true
	}
	return 0, false
}

func (e *Engine) nextBlockLocked() uint64 {
	if hi, ok := e.syncedHiLocked(); ok {
		return hi + 1
	}
	return e.startBlock
}

func (e *Engine) segIDsLocked() []uint64 {
	ids := make([]uint64, len(e.segs))
	for i, s := range e.segs {
		ids[i] = s.ID
	}
	return ids
}

func (e *Engine) hashlessBoundaryLocked() (int, uint64, bool) {
	last := -1
	for i, s := range e.segs {
		if s.HiHash == ([32]byte{}) {
			last = i
		} else {
			break
		}
	}
	if last < 0 {
		return -1, 0, false
	}
	return last, e.segs[last].HiBlock, true
}

func (e *Engine) hashlessAnchorHashLocked(lastIdx int, boundary uint64) ([32]byte, bool) {
	var nextParent [32]byte
	hasNextParent := false
	if lastIdx+1 < len(e.segs) {
		if r, ok := e.segs[lastIdx+1].BlockRefAt(e.segs[lastIdx+1].LoBlock); ok {
			nextParent = r.ParentHash
			hasNextParent = true
		}
	} else if len(e.live.blocks) > 0 && e.live.blocks[0].Ref.Number == boundary+1 {
		nextParent = e.live.blocks[0].Ref.ParentHash
		hasNextParent = true
	}
	if e.hasAnchor {
		if e.anchorBlock != boundary {
			return [32]byte{}, false
		}
		if hasNextParent && nextParent != e.anchorHash {
			return [32]byte{}, false
		}
		return e.anchorHash, true
	}
	if hasNextParent {
		return nextParent, true
	}
	return [32]byte{}, false
}

func (e *Engine) expectedParentHashLocked(nextBlk uint64) ([32]byte, bool) {
	if nextBlk == 0 {
		return [32]byte{}, true
	}
	prev := nextBlk - 1
	if blk, ok := e.live.getBlock(prev); ok {
		return blk.Ref.Hash, true
	}
	for i := len(e.segs) - 1; i >= 0; i-- {
		s := e.segs[i]
		if prev >= s.LoBlock && prev <= s.HiBlock {
			if prev == s.HiBlock && s.HiHash != [32]byte{} {
				return s.HiHash, true
			}
			if r, ok := s.BlockRefAt(prev); ok {
				return r.Hash, true
			}
			if prev == s.HiBlock && s.HiHash == ([32]byte{}) {
				return e.hashlessAnchorHashLocked(i, prev)
			}
		}
	}
	return [32]byte{}, false
}

func (e *Engine) storedHashAtLocked(blk uint64) ([32]byte, bool) {
	if b, ok := e.live.getBlock(blk); ok {
		return b.Ref.Hash, true
	}
	lo, hi := 0, len(e.segs)
	for lo < hi {
		m := lo + ((hi - lo) >> 1)
		if e.segs[m].HiBlock < blk {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo >= len(e.segs) || blk < e.segs[lo].LoBlock {
		return [32]byte{}, false
	}
	s := e.segs[lo]
	if blk == s.HiBlock && s.HiHash != [32]byte{} {
		return s.HiHash, true
	}
	if r, ok := s.BlockRefAt(blk); ok {
		return r.Hash, true
	}
	return [32]byte{}, false
}

func (e *Engine) flushDirtyDirLocked() error {
	if !e.manifestDirDirty {
		return nil
	}
	if err := checkFailPoint("manifest.syncdir"); err != nil {
		return err
	}
	if err := syncDir(e.dir); err != nil {
		return err
	}
	e.manifestDirDirty = false
	pending := e.pendingGCGens
	e.pendingGCGens = nil
	removeGens(e.dir, pending)
	return nil
}

func (e *Engine) setLiveStateLocked(nextGen, liveGen uint64, f *os.File, length int64) {
	if e.liveFile != nil && e.liveFile != f {
		_ = e.liveFile.Close()
	}
	e.nextGen = nextGen
	e.liveGen = liveGen
	e.liveFile = f
	e.liveLen = length
	e.liveTailTorn = false
}

func (e *Engine) publishManifestLocked(nextGen, newLiveGen uint64, segGens []uint64, obsolete []genRef, onApply func(), onAbort func()) error {
	m := Manifest{NextGen: nextGen, LiveGen: newLiveGen, SegGens: segGens}
	res := m.saveAtomic(e.dir)
	switch res.kind {
	case manifestDurable:
		onApply()
		removeGens(e.dir, obsolete)
		return nil
	case manifestRenamedDirDirty:
		onApply()
		e.manifestDirDirty = true
		e.pendingGCGens = append(e.pendingGCGens, obsolete...)
		return res.err
	default:
		onAbort()
		return res.err
	}
}

func (e *Engine) healTornLiveLocked() error {
	if !e.liveTailTorn || e.liveGen == 0 {
		e.liveTailTorn = false
		return nil
	}
	oldLive := e.liveGen
	newLG := e.nextGen
	nextGen := newLG + 1
	f, endLen, endOffs, err := writeNewLiveLog(e.dir, newLG, e.segNextLoLocked(), e.live.blocks, "live.heal.write")
	if err != nil {
		return err
	}
	return e.publishManifestLocked(
		nextGen, newLG, e.segIDsLocked(),
		[]genRef{{isLive: true, id: oldLive}},
		func() {
			e.setLiveStateLocked(nextGen, newLG, f, endLen)
			e.live.endOffs = endOffs
		},
		func() {
			f.Close()
			removeGen(e.dir, genRef{isLive: true, id: newLG})
		},
	)
}

func (e *Engine) LiveBaseBlock() uint64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.segNextLoLocked()
}

func (e *Engine) SegmentCount() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.segs)
}

func (e *Engine) IndexedRange() (uint64, uint64, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	hi, ok := e.syncedHiLocked()
	if !ok {
		return 0, 0, false
	}
	return e.startBlock, hi, true
}

func (e *Engine) VerifyIntegrity() error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	m, exists, err := loadManifest(e.dir)
	if err != nil {
		return err
	}
	if exists && (m.LiveGen != e.liveGen || len(m.SegGens) != len(e.segs)) {
		return fmt.Errorf("mip16index: MANIFEST diverged from open Engine")
	}
	for _, seg := range e.segs {
		if err := seg.VerifyIntegrity(); err != nil {
			return err
		}
	}
	if e.liveGen > 0 {
		raw, err := os.ReadFile(liveLogPath(e.dir, e.liveGen))
		if err != nil {
			return err
		}
		if len(raw) < walHeaderLen || string(raw[0:8]) != walMagic {
			return fmt.Errorf("mip16index: corrupt LVWL0003 header")
		}
	}
	return nil
}

func (e *Engine) Reset(startBlock uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.requireWritableLocked(); err != nil {
		return err
	}
	if err := e.flushDirtyDirLocked(); err != nil {
		return err
	}
	if err := e.rollbackToLocked(0, false); err != nil {
		return err
	}
	e.startBlock = startBlock
	return nil
}

func (e *Engine) PushBlock(ev BlockEvent) error {
	tb, err := tipBlockFromEvent(ev)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.requireWritableLocked(); err != nil {
		return err
	}
	if err := e.flushDirtyDirLocked(); err != nil {
		return err
	}
	if err := e.healTornLiveLocked(); err != nil {
		return err
	}
	expectNum := e.nextBlockLocked()
	if tb.Ref.Number != expectNum {
		return fmt.Errorf("mip16index: expected block %d, got %d", expectNum, tb.Ref.Number)
	}
	if expParent, ok := e.expectedParentHashLocked(tb.Ref.Number); ok && tb.Ref.ParentHash != expParent {
		return fmt.Errorf("mip16index: parent hash mismatch at block %d", tb.Ref.Number)
	}
	if e.liveGen == 0 {
		newLG := e.nextGen
		nextGen := newLG + 1
		f, endLen, endOffs, err := writeNewLiveLog(e.dir, newLG, e.segNextLoLocked(), []*TipBlock{tb}, "live.write")
		if err != nil {
			return err
		}
		if err := e.publishManifestLocked(
			nextGen, newLG, e.segIDsLocked(), nil,
			func() {
				e.setLiveStateLocked(nextGen, newLG, f, endLen)
				e.live.pushRam(tb, endOffs[0])
			},
			func() {
				f.Close()
				removeGen(e.dir, genRef{isLive: true, id: newLG})
			},
		); err != nil {
			return err
		}
	} else {
		rec, err := encodeLiveRecord(tb, make([]byte, 0, walBlockHdrLen+len(tb.Postings)*8+4))
		if err != nil {
			return err
		}
		oldLen := e.liveLen
		newLen := oldLen + int64(len(rec))
		if err := checkFailPoint("live.write"); err != nil {
			e.liveTailTorn = true
			return err
		}
		if _, err := e.liveFile.Seek(oldLen, io.SeekStart); err != nil {
			e.liveTailTorn = true
			return err
		}
		if _, err := e.liveFile.Write(rec); err != nil {
			e.liveTailTorn = true
			return err
		}
		if err := checkFailPoint("live.sync"); err != nil {
			e.liveTailTorn = true
			return err
		}
		if err := e.liveFile.Sync(); err != nil {
			e.liveTailTorn = true
			return err
		}
		e.liveLen = newLen
		e.live.pushRam(tb, newLen)
	}

	threshold := e.cfg.SealBlocks + e.cfg.UnfinalizedWindow
	if e.cfg.SealBlocks > 0 && e.live.len() >= threshold {
		sealN := e.live.len() - e.cfg.UnfinalizedWindow
		if err := e.sealPrefixLocked(sealN); err != nil {
			return err
		}
		if err := e.compactLocked(); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) FlushSealed() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.requireWritableLocked(); err != nil {
		return err
	}
	if err := e.flushDirtyDirLocked(); err != nil {
		return err
	}
	if e.live.len() > 0 {
		if err := e.sealPrefixLocked(e.live.len()); err != nil {
			return err
		}
	}
	return e.compactLocked()
}

func (e *Engine) sealPrefixLocked(totalN int) error {
	if totalN <= 0 || totalN > e.live.len() {
		return nil
	}
	nextGen := e.nextGen
	var built []*HistorySegment
	cleanupBuilt := func() {
		for _, s := range built {
			s.Close()
			RemoveSegmentFiles(e.dir, s.ID)
		}
	}
	for pos := 0; pos < totalN; {
		end := pos
		var txSum uint64
		for end < totalN {
			tc := uint64(e.live.blocks[end].TxCount)
			if end > pos && txSum+tc > e.cfg.MaxSegTxs {
				break
			}
			txSum += tc
			end++
		}
		segID := nextGen
		nextGen++
		seg, err := BuildSegmentFromBlocks(e.dir, segID, e.live.blocks[pos:end], e.cfg.WriteBlk)
		if err != nil {
			cleanupBuilt()
			return err
		}
		built = append(built, seg)
		pos = end
	}
	oldLiveGen := e.liveGen
	var newLG uint64
	var newFile *os.File
	var newLen int64
	var newEndOffs []int64
	if e.live.len() > totalN {
		newLG = nextGen
		nextGen++
		var err error
		newFile, newLen, newEndOffs, err = writeNewLiveLog(e.dir, newLG, built[len(built)-1].HiBlock+1, e.live.blocks[totalN:], "live.seal.write")
		if err != nil {
			cleanupBuilt()
			return err
		}
	}
	nextSegGens := e.segIDsLocked()
	for _, s := range built {
		nextSegGens = append(nextSegGens, s.ID)
	}
	var obsolete []genRef
	if oldLiveGen > 0 {
		obsolete = append(obsolete, genRef{isLive: true, id: oldLiveGen})
	}
	return e.publishManifestLocked(
		nextGen, newLG, nextSegGens, obsolete,
		func() {
			e.setLiveStateLocked(nextGen, newLG, newFile, newLen)
			e.segs = append(e.segs, built...)
			e.live.popFrontN(totalN, newEndOffs)
		},
		func() {
			if newFile != nil {
				newFile.Close()
			}
			if newLG > 0 {
				removeGen(e.dir, genRef{isLive: true, id: newLG})
			}
			cleanupBuilt()
		},
	)
}

func (e *Engine) compactLocked() error {
	for {
		idx, group, ok := pickCompactGroup(e.segs, e.cfg.MaxSegBytes, e.cfg.MaxSegTxs, e.cfg.CompactFanin)
		if !ok {
			return nil
		}
		mergedID := e.nextGen
		nextGen := mergedID + 1
		merged, err := MergeSegments(e.dir, mergedID, group)
		if err != nil {
			return err
		}
		count := len(group)
		nextSegGens := make([]uint64, 0, len(e.segs)-count+1)
		for _, s := range e.segs[:idx] {
			nextSegGens = append(nextSegGens, s.ID)
		}
		nextSegGens = append(nextSegGens, mergedID)
		for _, s := range e.segs[idx+count:] {
			nextSegGens = append(nextSegGens, s.ID)
		}
		obsolete := make([]genRef, count)
		oldSegs := make([]*HistorySegment, count)
		for i, s := range group {
			obsolete[i] = genRef{isLive: false, id: s.ID}
			oldSegs[i] = s
		}
		if err := e.publishManifestLocked(
			nextGen, e.liveGen, nextSegGens, obsolete,
			func() {
				e.nextGen = nextGen
				newSegs := make([]*HistorySegment, 0, len(e.segs)-count+1)
				newSegs = append(newSegs, e.segs[:idx]...)
				newSegs = append(newSegs, merged)
				newSegs = append(newSegs, e.segs[idx+count:]...)
				e.segs = newSegs
				for _, s := range oldSegs {
					s.Close()
				}
			},
			func() {
				merged.Close()
				RemoveSegmentFiles(e.dir, mergedID)
			},
		); err != nil {
			return err
		}
	}
}

func (e *Engine) RollbackTo(keepBlock uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.requireWritableLocked(); err != nil {
		return err
	}
	if err := e.flushDirtyDirLocked(); err != nil {
		return err
	}
	return e.rollbackToLocked(keepBlock, keepBlock >= e.startBlock)
}

func (e *Engine) ResetToFloor(newStart uint64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.requireWritableLocked(); err != nil {
		return err
	}
	if err := e.flushDirtyDirLocked(); err != nil {
		return err
	}
	if err := e.rollbackToLocked(0, false); err != nil {
		return err
	}
	clearAnchor(e.dir)
	e.hasAnchor = false
	e.anchorBlock = 0
	e.anchorHash = [32]byte{}
	e.startBlock = newStart
	return nil
}

func (e *Engine) rollbackToLocked(keepBlk uint64, hasKeep bool) error {
	shallow := false
	if hasKeep {
		if len(e.segs) > 0 {
			shallow = keepBlk >= e.segs[len(e.segs)-1].HiBlock
		} else {
			shallow = keepBlk >= e.startBlock
		}
	} else {
		shallow = len(e.segs) == 0
	}
	oldLiveGen := e.liveGen
	if shallow {
		hi, ok := e.live.hiBlock()
		if !ok || (hasKeep && hi <= keepBlk) {
			return nil
		}
		keepCount := 0
		if hasKeep {
			for keepCount < len(e.live.blocks) && e.live.blocks[keepCount].Ref.Number <= keepBlk {
				keepCount++
			}
		}
		nextGen := e.nextGen
		var newLG uint64
		var newFile *os.File
		var newLen int64
		var newEndOffs []int64
		if keepCount > 0 {
			newLG = nextGen
			nextGen++
			var err error
			newFile, newLen, newEndOffs, err = writeNewLiveLog(e.dir, newLG, e.segNextLoLocked(), e.live.blocks[:keepCount], "live.rollback.write")
			if err != nil {
				return err
			}
		}
		var obsolete []genRef
		if oldLiveGen > 0 {
			obsolete = append(obsolete, genRef{isLive: true, id: oldLiveGen})
		}
		return e.publishManifestLocked(
			nextGen, newLG, e.segIDsLocked(), obsolete,
			func() {
				e.setLiveStateLocked(nextGen, newLG, newFile, newLen)
				if hasKeep {
					e.live.rollbackRam(keepBlk)
				} else {
					e.live.clear()
				}
				e.live.endOffs = newEndOffs
			},
			func() {
				if newFile != nil {
					newFile.Close()
				}
				if newLG > 0 {
					removeGen(e.dir, genRef{isLive: true, id: newLG})
				}
			},
		)
	}

	keepSegs := 0
	if hasKeep {
		for keepSegs < len(e.segs) && e.segs[keepSegs].HiBlock <= keepBlk {
			keepSegs++
		}
	}
	nextSegGens := make([]uint64, keepSegs)
	for i := 0; i < keepSegs; i++ {
		nextSegGens[i] = e.segs[i].ID
	}
	obsolete := make([]genRef, 0, len(e.segs)-keepSegs+1)
	dropped := make([]*HistorySegment, 0, len(e.segs)-keepSegs)
	for i := keepSegs; i < len(e.segs); i++ {
		obsolete = append(obsolete, genRef{isLive: false, id: e.segs[i].ID})
		dropped = append(dropped, e.segs[i])
	}
	if oldLiveGen > 0 {
		obsolete = append(obsolete, genRef{isLive: true, id: oldLiveGen})
	}
	nextGen := e.nextGen
	return e.publishManifestLocked(
		nextGen, 0, nextSegGens, obsolete,
		func() {
			e.live.clear()
			e.setLiveStateLocked(nextGen, 0, nil, 0)
			e.segs = e.segs[:keepSegs]
			for _, s := range dropped {
				s.Close()
			}
			if _, b, hasH := e.hashlessBoundaryLocked(); !hasH || !e.hasAnchor || e.anchorBlock != b {
				clearAnchor(e.dir)
				e.hasAnchor = false
				e.anchorBlock = 0
				e.anchorHash = [32]byte{}
			}
		},
		func() {},
	)
}

func (e *Engine) Reconcile(headNum uint64, getHash func(uint64) ([32]byte, bool)) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.requireWritableLocked(); err != nil {
		return 0, err
	}
	if err := e.flushDirtyDirLocked(); err != nil {
		return 0, err
	}
	hi, ok := e.syncedHiLocked()
	if !ok {
		return e.startBlock, nil
	}
	lastHIdx, hashlessBnd, hasHashless := e.hashlessBoundaryLocked()
	// A syncing node cannot establish a fork below the imported snapshot yet.
	if hasHashless && headNum < hashlessBnd {
		return e.nextBlockLocked(), nil
	}
	if headNum < e.startBlock {
		if err := e.rollbackToLocked(0, false); err != nil {
			return 0, err
		}
		return e.startBlock, nil
	}
	if hasHashless {
		canonBnd, ok := getHash(hashlessBnd)
		if !ok {
			return 0, fmt.Errorf("mip16index: canonical hash unavailable at anchor block %d", hashlessBnd)
		}
		expAnc, hasExp := e.hashlessAnchorHashLocked(lastHIdx, hashlessBnd)
		if hasExp && canonBnd != expAnc {
			if err := e.rollbackToLocked(0, false); err != nil {
				return 0, err
			}
			return e.startBlock, nil
		}
		if !e.hasAnchor || e.anchorBlock != hashlessBnd || e.anchorHash != canonBnd {
			if err := saveAnchor(e.dir, hashlessBnd, canonBnd); err != nil {
				return 0, err
			}
			e.hasAnchor = true
			e.anchorBlock = hashlessBnd
			e.anchorHash = canonBnd
		}
	}
	checkHi := min(hi, headNum)
	if liveLo, hasLive := e.live.loBlock(); hasLive && checkHi >= liveLo {
		for b := checkHi; b >= liveLo; b-- {
			blk, _ := e.live.getBlock(b)
			canon, ok := getHash(b)
			if !ok {
				return 0, fmt.Errorf("mip16index: canonical hash unavailable at block %d", b)
			}
			if canon == blk.Ref.Hash {
				if b < hi {
					if err := e.rollbackToLocked(b, true); err != nil {
						return 0, err
					}
				}
				return b + 1, nil
			}
			if b == liveLo {
				break
			}
		}
	}
	for i := len(e.segs) - 1; i >= 0; i-- {
		seg := e.segs[i]
		if seg.LoBlock > checkHi {
			continue
		}
		top := min(checkHi, seg.HiBlock)
		if hasHashless && i == lastHIdx && top == hashlessBnd {
			if top < hi {
				if err := e.rollbackToLocked(top, true); err != nil {
					return 0, err
				}
			}
			return top + 1, nil
		}
		if top == seg.HiBlock && seg.HiHash != [32]byte{} {
			canon, ok := getHash(top)
			if !ok {
				return 0, fmt.Errorf("mip16index: canonical hash unavailable at block %d", top)
			}
			if canon == seg.HiHash {
				if top < hi {
					if err := e.rollbackToLocked(top, true); err != nil {
						return 0, err
					}
				}
				return top + 1, nil
			}
		} else if bref, hasRef := seg.BlockRefAt(top); hasRef {
			canon, ok := getHash(top)
			if !ok {
				return 0, fmt.Errorf("mip16index: canonical hash unavailable at block %d", top)
			}
			if canon == bref.Hash {
				if top == seg.HiBlock {
					if top < hi {
						if err := e.rollbackToLocked(top, true); err != nil {
							return 0, err
						}
					}
					return top + 1, nil
				}
				hasKeep := seg.LoBlock > e.startBlock
				keep := uint64(0)
				if hasKeep {
					keep = seg.LoBlock - 1
				}
				if err := e.rollbackToLocked(keep, hasKeep); err != nil {
					return 0, err
				}
				return e.nextBlockLocked(), nil
			}
		}
	}
	if err := e.rollbackToLocked(0, false); err != nil {
		return 0, err
	}
	return e.startBlock, nil
}

func (e *Engine) CoversRange(lo, hi uint64, needTraces bool, getHash func(uint64) ([32]byte, bool)) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.coversRangeLocked(lo, hi, needTraces, getHash)
}

func (e *Engine) coversRangeLocked(lo, hi uint64, needTraces bool, getHash func(uint64) ([32]byte, bool)) bool {
	if lo > hi {
		return true
	}
	if lo == 0 {
		if _, ok := getHash(0); !ok {
			return false
		}
		if hi == 0 {
			return true
		}
		if e.startBlock == 1 {
			lo = 1
		}
	}
	idxHi, ok := e.syncedHiLocked()
	if !ok || lo < e.startBlock || hi > idxHi {
		return false
	}
	lastHIdx, hashlessBnd, hasHashless := e.hashlessBoundaryLocked()
	if hasHashless {
		ah, aok := e.hashlessAnchorHashLocked(lastHIdx, hashlessBnd)
		if !aok {
			return false
		}
		canon, cok := getHash(hashlessBnd)
		if !cok || canon != ah {
			return false
		}
	}
	checkBlock := func(b uint64) bool {
		if hasHashless && b <= hashlessBnd {
			return true
		}
		stored, has := e.storedHashAtLocked(b)
		if !has {
			return false
		}
		canon, ok := getHash(b)
		return ok && canon == stored
	}
	if !checkBlock(idxHi) {
		return false
	}
	if hi != idxHi && !checkBlock(hi) {
		return false
	}
	if lo != hi && lo != idxHi && !checkBlock(lo) {
		return false
	}
	l, r := 0, len(e.segs)
	for l < r {
		m := l + ((r - l) >> 1)
		if e.segs[m].HiBlock < lo {
			l = m + 1
		} else {
			r = m
		}
	}
	for i := l; i < len(e.segs); i++ {
		seg := e.segs[i]
		if seg.LoBlock > hi {
			break
		}
		if needTraces && !seg.AllTracedIn(lo, hi) {
			return false
		}
		if seg.HiBlock != idxHi && seg.HiBlock != hi && seg.HiBlock != lo {
			if !checkBlock(seg.HiBlock) {
				return false
			}
		}
	}
	if needTraces {
		if liveLo, hasLive := e.live.loBlock(); hasLive {
			liveHi, _ := e.live.hiBlock()
			a := max(lo, liveLo)
			b := min(hi, liveHi)
			if a <= b && !e.live.allTracedIn(a, b) {
				return false
			}
		}
	}
	return true
}

func (e *Engine) QueryCandidatesChecked(clauses [][]uint64, fromBlock, toBlock uint64, desc, needTraces bool, getHash func(uint64) ([32]byte, bool)) ([]BlockTx, bool) {
	cands, _, _, ok := e.QueryCandidatesBatchChecked(clauses, fromBlock, toBlock, desc, needTraces, 0, getHash)
	return cands, ok
}

func (e *Engine) QueryCandidatesBatchChecked(clauses [][]uint64, fromBlock, toBlock uint64, desc, needTraces bool, maxBlocks int, getHash func(uint64) ([32]byte, bool)) ([]BlockTx, uint64, bool, bool) {
	if len(clauses) == 0 {
		return nil, 0, false, false
	}
	return e.QueryCandidatesBatchPlanChecked(func(uint32, bool) ([][]uint64, bool) {
		return clauses, true
	}, fromBlock, toBlock, desc, needTraces, maxBlocks, getHash)
}

func (e *Engine) QueryCandidatesBatchPlanChecked(planFn ClausePlanFunc, fromBlock, toBlock uint64, desc, needTraces bool, maxBlocks int, getHash func(uint64) ([32]byte, bool)) ([]BlockTx, uint64, bool, bool) {
	if planFn == nil {
		return nil, 0, false, false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if !e.coversRangeLocked(fromBlock, toBlock, needTraces, getHash) {
		return nil, 0, false, false
	}
	return e.queryCandidatesBatchPlanLocked(planFn, fromBlock, toBlock, desc, maxBlocks)
}

func (e *Engine) QueryCandidates(clauses [][]uint64, fromBlock, toBlock uint64, desc bool) []BlockTx {
	e.mu.RLock()
	defer e.mu.RUnlock()
	cands, _, _, _ := e.queryCandidatesBatchPlanLocked(func(uint32, bool) ([][]uint64, bool) {
		return clauses, len(clauses) > 0
	}, fromBlock, toBlock, desc, 0)
	return cands
}

func (e *Engine) queryCandidatesBatchPlanLocked(planFn ClausePlanFunc, fromBlock, toBlock uint64, desc bool, maxBlocks int) ([]BlockTx, uint64, bool, bool) {
	if fromBlock == 0 && e.startBlock == 1 {
		fromBlock = 1
	}
	if fromBlock > toBlock {
		// Empty range (e.g. genesis 0..0): still verify plan accepts standard flags.
		if _, ok := planFn(HistFlagHasBlk, true); !ok {
			return nil, 0, false, false
		}
		return nil, 0, false, true
	}
	// Pre-plan every intersecting segment + live tier so we fail closed before emitting any partial result.
	l, r := 0, len(e.segs)
	for l < r {
		m := l + ((r - l) >> 1)
		if e.segs[m].HiBlock < fromBlock {
			l = m + 1
		} else {
			r = m
		}
	}
	endSeg := l
	for endSeg < len(e.segs) && e.segs[endSeg].LoBlock <= toBlock {
		endSeg++
	}
	segClauses := make([][][]uint64, endSeg-l)
	for i := l; i < endSeg; i++ {
		seg := e.segs[i]
		a, b := max(fromBlock, seg.LoBlock), min(toBlock, seg.HiBlock)
		cl, ok := planFn(seg.Flags, seg.AllTracedIn(a, b))
		if !ok || len(cl) == 0 {
			return nil, 0, false, false
		}
		segClauses[i-l] = cl
	}
	var liveClauses [][]uint64
	hasLiveSlice := false
	var liveA, liveB uint64
	if liveLo, hasLive := e.live.loBlock(); hasLive {
		liveHi, _ := e.live.hiBlock()
		liveA, liveB = max(fromBlock, liveLo), min(toBlock, liveHi)
		if liveA <= liveB {
			cl, ok := planFn(HistFlagHasBlk, e.live.allTracedIn(liveA, liveB))
			if !ok || len(cl) == 0 {
				return nil, 0, false, false
			}
			liveClauses = cl
			hasLiveSlice = true
		}
	}

	batch := blockBatchState{maxBlocks: maxBlocks}
	if desc {
		if hasLiveSlice {
			e.live.queryClauseTxsBatch(liveClauses, liveA, liveB, true, &batch)
		}
		for i := endSeg - 1; i >= l && !batch.stopped; i-- {
			e.segs[i].queryClauseTxsBatch(segClauses[i-l], fromBlock, toBlock, true, &batch)
		}
	} else {
		for i := l; i < endSeg && !batch.stopped; i++ {
			e.segs[i].queryClauseTxsBatch(segClauses[i-l], fromBlock, toBlock, false, &batch)
		}
		if hasLiveSlice && !batch.stopped {
			e.live.queryClauseTxsBatch(liveClauses, liveA, liveB, false, &batch)
		}
	}
	return batch.out, batch.lastBlock, batch.stopped, true
}

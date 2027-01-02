package mip16index

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func testHash(b uint64, branch byte) [32]byte {
	var h [32]byte
	h[0] = branch
	binary.LittleEndian.PutUint64(h[1:9], b)
	h[31] = 0xaa
	return h
}

func testEvent(b uint64, branch byte, parent [32]byte, traced bool, txCount uint32, posts []Posting) BlockEvent {
	var miner [20]byte
	miner[0] = 0x11
	return BlockEvent{
		BlockNum:   b,
		BlockHash:  testHash(b, branch),
		ParentHash: parent,
		Miner:      miner,
		Timestamp:  1_700_000_000 + b*12,
		Traced:     traced,
		TxCount:    txCount,
		Postings:   posts,
	}
}

func TestCRC32CCombine(t *testing.T) {
	a := bytes.Repeat([]byte("hello-hist0003-prefix-"), 97)
	b := bytes.Repeat([]byte("world-slots-suffix-123"), 131)
	combined := append(append([]byte(nil), a...), b...)
	want := CRC32C(combined)
	got := CRC32CCombine(CRC32C(a), CRC32C(b), uint64(len(b)))
	if got != want {
		t.Fatalf("CRC32CCombine mismatch: got 0x%08x want 0x%08x", got, want)
	}
}

func TestThreeWayChunksAndZeroCopyMerge(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		SealBlocks:        32,
		UnfinalizedWindow: 8,
		MaxSegBytes:       DefaultMaxSegBytes,
		MaxSegTxs:         DefaultMaxSegTxs,
		CompactFanin:      4,
		WriteBlk:          true,
	}
	eng, rec, err := Open(dir, 1, cfg)
	if err != nil || rec {
		t.Fatalf("Open failed: rec=%v err=%v", rec, err)
	}
	defer eng.Close()

	// Exercise all 5 representations: Inline1, Inline2, Flat, Chunked-Bitmap (dense), Chunked-U16 (medium), Chunked-DV (sparse >65535).
	kInline1 := HashTagAddr(TagTxFrom, [20]byte{1})
	kInline2 := HashTagAddr(TagTxFrom, [20]byte{2})
	kFlat := HashTagAddr(TagTxFrom, [20]byte{3})
	kDense := HashTagAddr(TagLogAddr, [20]byte{4})  // every tx -> triggers BITMAP chunk
	kMed := HashTagAddr(TagLogAddr, [20]byte{5})    // every 25th tx -> triggers U16 chunk
	kSparse := HashTagAddr(TagLogAddr, [20]byte{6}) // sparse across wide range

	hashes := make(map[uint64][32]byte)
	var prev [32]byte
	var wantDenseMed []BlockTx

	for b := uint64(1); b <= 200; b++ {
		var posts []Posting
		txCnt := uint32(10)
		for ti := uint32(0); ti < txCnt; ti++ {
			g := (b-1)*uint64(txCnt) + uint64(ti)
			posts = append(posts, Posting{H42: kDense, TxIdx: ti})
			if g%25 == 0 {
				posts = append(posts, Posting{H42: kMed, TxIdx: ti})
				wantDenseMed = append(wantDenseMed, BlockTx{BlockNum: b, TxIndex: ti})
			}
			if g%11 == 0 {
				posts = append(posts, Posting{H42: kSparse, TxIdx: ti})
			}
		}
		if b == 5 {
			posts = append(posts, Posting{H42: kInline1, TxIdx: 3})
		}
		if b == 7 {
			posts = append(posts, Posting{H42: kInline2, TxIdx: 1}, Posting{H42: kInline2, TxIdx: 4})
		}
		if b >= 10 && b < 20 {
			posts = append(posts, Posting{H42: kFlat, TxIdx: 2})
		}
		ev := testEvent(b, 1, prev, b != 150, txCnt, posts)
		prev = ev.BlockHash
		hashes[b] = ev.BlockHash
		if err := eng.PushBlock(ev); err != nil {
			t.Fatalf("PushBlock(%d): %v", b, err)
		}
	}
	if err := eng.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity: %v", err)
	}
	if eng.SegmentCount() > 3 {
		t.Fatalf("expected 4-way compaction to collapse segments, got %d", eng.SegmentCount())
	}

	getHash := func(n uint64) ([32]byte, bool) {
		h, ok := hashes[n]
		return h, ok
	}

	// Exclusive lock check + OpenReadOnly concurrent check
	if _, _, err := Open(dir, 1, cfg); err == nil {
		t.Fatalf("second writable Open should fail on .lock")
	}
	ro, err := OpenReadOnly(dir, cfg)
	if err != nil {
		t.Fatalf("OpenReadOnly failed: %v", err)
	}
	defer ro.Close()

	// Trace coverage gap at block 150
	if eng.CoversRange(1, 200, true, getHash) {
		t.Fatalf("CoversRange should detect untraced block 150")
	}
	if !eng.CoversRange(1, 149, true, getHash) || !eng.CoversRange(151, 200, true, getHash) {
		t.Fatalf("CoversRange should pass outside untraced block 150")
	}

	// Verify ASC and DESC exact matches across all representations
	clauses := [][]uint64{{kDense}, {kMed}}
	asc, ok := eng.QueryCandidatesChecked(clauses, 1, 200, false, false, getHash)
	if !ok || !slices.Equal(asc, wantDenseMed) {
		t.Fatalf("AND(dense, med) ASC mismatch: ok=%v got=%d want=%d", ok, len(asc), len(wantDenseMed))
	}
	desc := ro.QueryCandidates(clauses, 1, 200, true)
	wantDesc := slices.Clone(wantDenseMed)
	slices.Reverse(wantDesc)
	if !slices.Equal(desc, wantDesc) {
		t.Fatalf("AND(dense, med) DESC mismatch: got=%d want=%d", len(desc), len(wantDesc))
	}
	if got := ro.QueryCandidates([][]uint64{{kInline1}}, 1, 200, false); !slices.Equal(got, []BlockTx{{5, 3}}) {
		t.Fatalf("Inline1 mismatch: %+v", got)
	}
	if got := ro.QueryCandidates([][]uint64{{kInline2}}, 1, 200, true); !slices.Equal(got, []BlockTx{{7, 4}, {7, 1}}) {
		t.Fatalf("Inline2 DESC mismatch: %+v", got)
	}
	if got := ro.QueryCandidates([][]uint64{{kFlat}}, 1, 200, false); len(got) != 10 {
		t.Fatalf("Flat mismatch: got %d", len(got))
	}
	// Sub-range query across sealed + live boundary
	subWant := make([]BlockTx, 0)
	for _, x := range wantDenseMed {
		if x.BlockNum >= 50 && x.BlockNum <= 195 {
			subWant = append(subWant, x)
		}
	}
	subGot := eng.QueryCandidates(clauses, 50, 195, false)
	if !slices.Equal(subGot, subWant) {
		t.Fatalf("sub-range mismatch: got %d want %d", len(subGot), len(subWant))
	}
	// OR clause + AND clause
	orGot := eng.QueryCandidates([][]uint64{{kInline1, kInline2}}, 1, 200, false)
	if !slices.Equal(orGot, []BlockTx{{5, 3}, {7, 1}, {7, 4}}) {
		t.Fatalf("OR mismatch: %+v", orGot)
	}
}

func TestFailpointsAndZeroTruncateCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	// Place unrelated file to ensure gcOrphans NEVER deletes it.
	unrelated := filepath.Join(dir, "keep-me.txt")
	if err := os.WriteFile(unrelated, []byte("do not touch"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		SealBlocks:        16,
		UnfinalizedWindow: 4,
		CompactFanin:      4,
		WriteBlk:          true,
	}
	eng, _, err := Open(dir, 1, cfg)
	if err != nil {
		t.Fatal(err)
	}
	k := HashTagAddr(TagTxFrom, [20]byte{0x42})
	var prev [32]byte
	for b := uint64(1); b <= 10; b++ {
		ev := testEvent(b, 1, prev, true, 2, []Posting{{H42: k, TxIdx: 1}})
		prev = ev.BlockHash
		if err := eng.PushBlock(ev); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Inject live.sync failure -> sets liveTailTorn; next push heals via rotation without in-place truncate!
	failPointHook = func(op string) error {
		if op == "live.sync" {
			failPointHook = nil
			return errors.New("injected live.sync error")
		}
		return nil
	}
	ev11 := testEvent(11, 1, prev, true, 2, []Posting{{H42: k, TxIdx: 0}})
	if err := eng.PushBlock(ev11); err == nil {
		t.Fatalf("expected live.sync error")
	}
	if !eng.liveTailTorn {
		t.Fatalf("expected liveTailTorn=true after live.sync error")
	}
	oldLiveGen := eng.liveGen
	if err := eng.PushBlock(ev11); err != nil {
		t.Fatalf("heal + retry PushBlock(11) failed: %v", err)
	}
	if eng.liveGen == oldLiveGen || eng.liveTailTorn {
		t.Fatalf("expected live log rotation on heal: old=%d new=%d torn=%v", oldLiveGen, eng.liveGen, eng.liveTailTorn)
	}
	prev = ev11.BlockHash

	// 2. Inject manifest.syncdir failure during FlushSealed -> RenamedDirDirty MUST preserve old live log until next syncDir succeeds!
	oldLiveGen2 := eng.liveGen
	failPointHook = func(op string) error {
		if op == "manifest.syncdir" {
			failPointHook = nil
			return errors.New("injected syncdir error")
		}
		return nil
	}
	if err := eng.FlushSealed(); err == nil {
		t.Fatalf("expected manifest.syncdir error")
	}
	if !eng.manifestDirDirty {
		t.Fatalf("expected manifestDirDirty=true")
	}
	if _, err := os.Stat(liveLogPath(dir, oldLiveGen2)); err != nil {
		t.Fatalf("old live log was prematurely deleted before dir sync: %v", err)
	}
	// Next push flushes dirty dir, deletes pending obsolete live log, and commits block 12 cleanly.
	ev12 := testEvent(12, 1, prev, true, 2, []Posting{{H42: k, TxIdx: 1}})
	if err := eng.PushBlock(ev12); err != nil {
		t.Fatalf("PushBlock(12) after dirty dir failed: %v", err)
	}
	if eng.manifestDirDirty {
		t.Fatalf("expected manifestDirDirty cleared")
	}
	if _, err := os.Stat(liveLogPath(dir, oldLiveGen2)); !os.IsNotExist(err) {
		t.Fatalf("expected obsolete live log GC'd after durable syncdir")
	}
	livePath := liveLogPath(dir, eng.liveGen)
	eng.Close()

	// 3. Append garbage bytes (simulated torn power-loss write) to active live log and reopen!
	f, err := os.OpenFile(livePath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{1, 1, 0, 0, 0xde, 0xad, 0xbe, 0xef, 0x99})
	f.Close()

	eng2, recovered, err := Open(dir, 1, cfg)
	if err != nil {
		t.Fatalf("reopen after torn tail failed: %v", err)
	}
	if !recovered {
		t.Fatalf("expected recovered=true for torn live tail")
	}
	lo, hi, ok := eng2.IndexedRange()
	if !ok || lo != 1 || hi != 12 {
		t.Fatalf("unexpected range after torn replay: %d..%d ok=%v", lo, hi, ok)
	}
	eng2.Close()

	// Unrelated file must still exist untouched!
	if data, err := os.ReadFile(unrelated); err != nil || string(data) != "do not touch" {
		t.Fatalf("unrelated file harmed by gcOrphans: err=%v data=%q", err, string(data))
	}
}

func TestReorgsUnavailableHashAndMaxSegTxs(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		SealBlocks:        8,
		UnfinalizedWindow: 4,
		MaxSegTxs:         15, // force segment split during sealing
		CompactFanin:      4,
		WriteBlk:          true,
	}
	eng, _, err := Open(dir, 1, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	k := HashTagAddr(TagTxTo, [20]byte{0x77})
	hashes := make(map[uint64][32]byte)
	var prev [32]byte
	for b := uint64(1); b <= 20; b++ {
		ev := testEvent(b, 1, prev, true, 5, []Posting{{H42: k, TxIdx: 0}})
		prev = ev.BlockHash
		hashes[b] = ev.BlockHash
		if err := eng.PushBlock(ev); err != nil {
			t.Fatal(err)
		}
	}
	// MaxSegTxs=15 with 5 txs/blk -> max 3 blocks per segment -> multiple sealed segments!
	if eng.SegmentCount() < 4 {
		t.Fatalf("expected MaxSegTxs cap to produce >=4 segments, got %d", eng.SegmentCount())
	}

	// Unavailable hash must error without deleting index.
	if _, err := eng.Reconcile(20, func(uint64) ([32]byte, bool) { return [32]byte{}, false }); err == nil {
		t.Fatalf("expected error on unavailable hash")
	}
	if _, hi, ok := eng.IndexedRange(); !ok || hi != 20 {
		t.Fatalf("unavailable hash modified index: hi=%d ok=%v", hi, ok)
	}

	// Shorter fork at block 18 (new head 18) -> shallow live rollback
	hashes[18] = testHash(18, 2)
	delete(hashes, 19)
	delete(hashes, 20)
	next, err := eng.Reconcile(18, func(n uint64) ([32]byte, bool) { h, ok := hashes[n]; return h, ok })
	if err != nil || next != 18 {
		t.Fatalf("shallow Reconcile failed: next=%d err=%v", next, err)
	}
	if err := eng.PushBlock(testEvent(18, 2, hashes[17], true, 2, []Posting{{H42: k, TxIdx: 1}})); err != nil {
		t.Fatal(err)
	}

	// Deep fork at block 4 -> drops sealed segments >=4 cleanly
	hashes[4] = testHash(4, 3)
	for b := uint64(5); b <= 18; b++ {
		delete(hashes, b)
	}
	next, err = eng.Reconcile(4, func(n uint64) ([32]byte, bool) { h, ok := hashes[n]; return h, ok })
	if err != nil || next > 4 {
		t.Fatalf("deep Reconcile failed: next=%d err=%v", next, err)
	}
	if err := eng.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity after deep reorg: %v", err)
	}
}

func TestCrossOpenEnvFixture(t *testing.T) {
	dir := os.Getenv("MIP16_CROSS_DIR")
	if dir == "" {
		t.Skip("MIP16_CROSS_DIR not set")
	}
	eng, err := OpenReadOnly(dir, DefaultConfig())
	if err != nil {
		t.Fatalf("OpenReadOnly(%s): %v", dir, err)
	}
	defer eng.Close()
	if err := eng.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity(%s): %v", dir, err)
	}
	lo, hi, ok := eng.IndexedRange()
	if !ok || hi < lo {
		t.Fatalf("unexpected IndexedRange: %d..%d ok=%v", lo, hi, ok)
	}
	qRaw, qErr := os.ReadFile(filepath.Join(dir, "queries.txt"))
	bRaw, bErr := os.ReadFile(filepath.Join(dir, "blocks.txt"))
	if qErr == nil && bErr == nil {
		hashes := make(map[uint64][32]byte)
		for _, line := range strings.Split(string(bRaw), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			bn, _ := strconv.ParseUint(f[0], 10, 64)
			var h [32]byte
			b, _ := hex.DecodeString(f[1])
			copy(h[:], b)
			hashes[bn] = h
		}
		getHash := func(n uint64) ([32]byte, bool) { h, ok := hashes[n]; return h, ok }
		checked := 0
		for _, line := range strings.Split(string(qRaw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			p := strings.Fields(line)
			kind := p[0]
			qLo, _ := strconv.ParseUint(p[1], 10, 64)
			qHi, _ := strconv.ParseUint(p[2], 10, 64)
			desc := p[3] == "1"
			arg := p[4]
			var want []BlockTx
			if p[5] != "-" {
				for _, pair := range strings.Split(p[5], ",") {
					bt := strings.Split(pair, ":")
					bn, _ := strconv.ParseUint(bt[0], 10, 64)
					ti, _ := strconv.ParseUint(bt[1], 10, 32)
					want = append(want, BlockTx{BlockNum: bn, TxIndex: uint32(ti)})
				}
			}
			var got []BlockTx
			var qOk bool
			switch kind {
			case "log":
				parts := strings.Split(arg, ":")
				var addr [20]byte
				var t0, t1 [32]byte
				ab, _ := hex.DecodeString(parts[0])
				t0b, _ := hex.DecodeString(parts[1])
				t1b, _ := hex.DecodeString(parts[2])
				copy(addr[:], ab)
				copy(t0[:], t0b)
				copy(t1[:], t1b)
				got, _, _, qOk = eng.QueryCandidatesBatchPlanChecked(
					func(fl uint32, _ bool) ([][]uint64, bool) {
						return BuildLogClauses([][20]byte{addr}, [][][32]byte{{t0}, {t1}}, fl)
					}, qLo, qHi, desc, false, 64, getHash)
			case "tx":
				var from [20]byte
				fb, _ := hex.DecodeString(arg)
				copy(from[:], fb)
				got, _, _, qOk = eng.QueryCandidatesBatchPlanChecked(
					func(fl uint32, tr bool) ([][]uint64, bool) {
						return BuildTxClauses([][20]byte{from}, nil, nil, fl, tr)
					}, qLo, qHi, desc, false, 64, getHash)
			default:
				var from [20]byte
				fb, _ := hex.DecodeString(arg)
				copy(from[:], fb)
				got, _, _, qOk = eng.QueryCandidatesBatchPlanChecked(
					func(fl uint32, _ bool) ([][]uint64, bool) {
						return BuildFrameClauses([][20]byte{from}, nil, nil, true, fl)
					}, qLo, qHi, desc, true, 64, getHash)
			}
			if !qOk {
				t.Fatalf("cross query rejected: %s", line)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("cross query mismatch (%s): got=%v want=%v", line, got, want)
			}
			checked++
		}
		if checked == 0 {
			t.Fatalf("queries.txt contained zero test queries")
		}
		t.Logf("Cross-opened %s and matched %d/%d queries: %d..=%d (%d segs)", dir, checked, checked, lo, hi, eng.SegmentCount())
		return
	}
	t.Logf("Cross-opened %s cleanly: %d..=%d (%d segs)", dir, lo, hi, eng.SegmentCount())
}

func TestGenesisCoverageAndBatchStreaming(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		SealBlocks:        8,
		UnfinalizedWindow: 4,
		CompactFanin:      4,
		WriteBlk:          true,
	}
	eng, _, err := Open(dir, 1, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	k := HashTagAddr(TagTxFrom, [20]byte{0x42})
	hashes := map[uint64][32]byte{0: testHash(0, 1)}
	prev := hashes[0]
	for b := uint64(1); b <= 30; b++ {
		var posts []Posting
		if b%2 == 0 {
			posts = []Posting{{H42: k, TxIdx: 0}, {H42: k, TxIdx: 2}}
		}
		ev := testEvent(b, 1, prev, true, 3, posts)
		prev = ev.BlockHash
		hashes[b] = ev.BlockHash
		if err := eng.PushBlock(ev); err != nil {
			t.Fatal(err)
		}
	}
	getHash := func(n uint64) ([32]byte, bool) { h, ok := hashes[n]; return h, ok }
	clauses := [][]uint64{{k}}

	// Genesis-inclusive range 0..30 and 0..0 must be covered when startBlock == 1.
	c0, ok0 := eng.QueryCandidatesChecked(clauses, 0, 0, false, false, getHash)
	if !ok0 || len(c0) != 0 {
		t.Fatalf("0..0 expected empty ok=true, got len=%d ok=%v", len(c0), ok0)
	}
	fullAsc, okAsc := eng.QueryCandidatesChecked(clauses, 0, 30, false, true, getHash)
	fullDesc, okDesc := eng.QueryCandidatesChecked(clauses, 0, 30, true, true, getHash)
	if !okAsc || !okDesc || len(fullAsc) != 30 || len(fullDesc) != 30 {
		t.Fatalf("0..30 expected 30 matches each, got asc=%d(%v) desc=%d(%v)", len(fullAsc), okAsc, len(fullDesc), okDesc)
	}

	// Missing genesis hash must fail closed for 0..30.
	noGen := func(n uint64) ([32]byte, bool) {
		if n == 0 {
			return [32]byte{}, false
		}
		return getHash(n)
	}
	if _, ok := eng.QueryCandidatesChecked(clauses, 0, 30, false, false, noGen); ok {
		t.Fatalf("expected ok=false when genesis hash unavailable")
	}

	// Non-1 startBlock must NOT claim coverage for 0..20.
	dir2 := t.TempDir()
	eng2, _, err := Open(dir2, 10, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close()
	if err := eng2.PushBlock(testEvent(10, 1, testHash(9, 1), true, 1, []Posting{{H42: k, TxIdx: 0}})); err != nil {
		t.Fatal(err)
	}
	if _, ok := eng2.QueryCandidatesChecked(clauses, 0, 10, false, false, func(n uint64) ([32]byte, bool) {
		return testHash(n, 1), true
	}); ok {
		t.Fatalf("startBlock=10 must not cover 0..10")
	}

	// Streaming batches across sealed + live tiers must match full output exactly for any batch size.
	for _, maxBlocks := range []int{1, 2, 5, 15, 32} {
		for _, desc := range []bool{false, true} {
			want := fullAsc
			if desc {
				want = fullDesc
			}
			var got []BlockTx
			curLo, curHi := uint64(0), uint64(30)
			batches := 0
			for {
				batches++
				chunk, lastBlk, hasMore, ok := eng.QueryCandidatesBatchChecked(clauses, curLo, curHi, desc, true, maxBlocks, getHash)
				if !ok {
					t.Fatalf("batch failed desc=%v maxBlocks=%d cur=%d..%d", desc, maxBlocks, curLo, curHi)
				}
				got = append(got, chunk...)
				if !hasMore {
					break
				}
				if desc {
					curHi = lastBlk - 1
				} else {
					curLo = lastBlk + 1
				}
			}
			if len(got) != len(want) {
				t.Fatalf("desc=%v maxBlocks=%d got %d != want %d (batches=%d)", desc, maxBlocks, len(got), len(want), batches)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("desc=%v maxBlocks=%d mismatch at %d: got %+v want %+v", desc, maxBlocks, i, got[i], want[i])
				}
			}
			if maxBlocks == 1 && batches != 15 {
				t.Fatalf("expected 15 batches for 15 matching blocks at maxBlocks=1, got %d", batches)
			}
			if maxBlocks == 15 && batches != 1 {
				t.Fatalf("expected 1 batch for 15 matching blocks at maxBlocks=15, got %d", batches)
			}
		}
	}
}

func TestInvalidAnchor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "anchor.json")
	if err := saveAnchor(dir, 4, testHash(4, 1)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]byte{raw[:len(raw)/2], raw[:len(raw)-1], []byte(`{"hash":"0x` + strings.Repeat("a", 64) + `"}`)} {
		if err := os.WriteFile(path, invalid, 0600); err != nil {
			t.Fatal(err)
		}
		if db, _, err := Open(dir, 1, DefaultConfig()); err == nil {
			db.Close()
			t.Fatal("opened an invalid snapshot anchor")
		}
		if db, err := OpenReadOnly(dir, DefaultConfig()); err == nil {
			db.Close()
			t.Fatal("read an invalid snapshot anchor")
		}
	}
}

func TestCdnSnapshotAnchorAndMixedLiveQuery(t *testing.T) {
	dir := t.TempDir()
	// Build a hashless CDN-format HIST0003 segment covering blocks 0..=4 (no .blk, hiHash=0,
	// flags = HistFlagUntypedTopics | HistFlagNoTx, atomic TagLogAddr + TagLogTopicAny + TagTraceFrom/To).
	addr := [20]byte{0xaa}
	topic0 := [32]byte{0x11}
	topic1 := [32]byte{0x22}
	sender := [20]byte{0xbb}
	sel := [4]byte{0xa9, 0x05, 0x9c, 0xbb}

	var cdnBlocks []*TipBlock
	for b := uint64(0); b <= 4; b++ {
		var posts []uint64
		if b == 2 {
			posts = []uint64{
				HashTagAddr(TagLogAddr, addr) & H42Mask,
				HashTagTopicAny(topic0) & H42Mask,
				HashTagTopicAny(topic1) & H42Mask,
				HashTagAddr(TagTraceFrom, sender) & H42Mask,
				HashTagAddr(TagTraceTo, addr) & H42Mask,
			}
		}
		cdnBlocks = append(cdnBlocks, &TipBlock{
			Ref:       BlockRef{Number: b, Hash: [32]byte{}, ParentHash: [32]byte{}},
			HasTraces: true,
			TxCount:   1,
			Postings:  posts,
		})
	}
	seg, err := BuildSegmentFromBlocksWithFlags(dir, 1, cdnBlocks, false, HistFlagUntypedTopics|HistFlagNoTx)
	if err != nil {
		t.Fatal(err)
	}
	seg.Close()
	m := Manifest{NextGen: 2, LiveGen: 0, SegGens: []uint64{1}}
	if mc := m.saveAtomic(dir); mc.err != nil {
		t.Fatal(mc.err)
	}

	hashes := make(map[uint64][32]byte)
	for b := uint64(0); b <= 8; b++ {
		hashes[b] = testHash(b, 1)
	}
	getHash := func(n uint64) ([32]byte, bool) { h, ok := hashes[n]; return h, ok }

	if err := saveAnchor(dir, 3, hashes[3]); err != nil {
		t.Fatal(err)
	}
	if db, _, err := Open(dir, 1, DefaultConfig()); err == nil {
		db.Close()
		t.Fatal("accepted a pin for the wrong snapshot boundary")
	}
	clearAnchor(dir)
	// A syncing node cannot validate the imported boundary yet. Preserve it across restart.
	waiting, _, err := Open(dir, 1, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	next, err := waiting.Reconcile(3, getHash)
	if closeErr := waiting.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || next != 5 {
		t.Fatalf("snapshot below sync boundary: next=%d err=%v", next, err)
	}
	eng, _, err := Open(dir, 1, Config{SealBlocks: 2, UnfinalizedWindow: 1, CompactFanin: 4, WriteBlk: true})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Unanchored fresh CDN snapshot fails closed until Reconcile pins anchor.json at block 4.
	logPlan := func(flags uint32, _ bool) ([][]uint64, bool) {
		return BuildLogClauses([][20]byte{addr}, [][][32]byte{{topic0}, {topic1}}, flags)
	}
	if _, _, _, ok := eng.QueryCandidatesBatchPlanChecked(logPlan, 0, 4, false, false, 64, getHash); ok {
		t.Fatalf("unanchored CDN snapshot must fail closed before Reconcile")
	}

	next, err = eng.Reconcile(8, getHash)
	if err != nil || next != 5 {
		t.Fatalf("Reconcile on CDN snapshot: next=%d err=%v (want 5, nil)", next, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "anchor.json")); err != nil {
		t.Fatalf("expected anchor.json to be persisted: %v", err)
	}

	// Push live blocks 5..=8 on top of CDN snapshot (blocks 5..=6 seal into hashed seg; 7..=8 stay live).
	for b := uint64(5); b <= 8; b++ {
		var posts []Posting
		if b == 6 || b == 8 {
			posts = []Posting{
				{H42: HashTagAddr(TagLogAddr, addr), TxIdx: 0},
				{H42: HashTagTopic(0, topic0), TxIdx: 0},
				{H42: HashTagTopic(1, topic1), TxIdx: 0},
				{H42: HashTagAddrT0(addr, topic0), TxIdx: 0},
				{H42: HashTagT0Ti(TagLogT0T1, topic0, topic1), TxIdx: 0},
				{H42: HashTagAddr(TagTxFrom, sender), TxIdx: 0},
				{H42: HashTagAddr(TagTxTo, addr), TxIdx: 0},
				{H42: HashTagAddrSel(TagTxToSel, addr, sel), TxIdx: 0},
				{H42: HashTagAddr(TagTraceFrom, sender), TxIdx: 0},
				{H42: HashTagAddr(TagTraceTo, addr), TxIdx: 0},
				{H42: HashTagAddrSel(TagTraceToSel, addr, sel), TxIdx: 0},
				{H42: HashTagAddr(TagEthOut, sender), TxIdx: 0},
				{H42: HashTagAddr(TagEthIn, addr), TxIdx: 0},
			}
		}
		if err := eng.PushBlock(testEvent(b, 1, hashes[b-1], true, 1, posts)); err != nil {
			t.Fatalf("PushBlock(%d): %v", b, err)
		}
	}

	// Single query across 0..=8 seamlessly hits CDN (block 2) + sealed live (block 6) + RAM live (block 8)!
	wantAsc := []BlockTx{{2, 0}, {6, 0}, {8, 0}}
	wantDesc := []BlockTx{{8, 0}, {6, 0}, {2, 0}}
	txPlan := func(flags uint32, allTraced bool) ([][]uint64, bool) {
		return BuildTxClauses([][20]byte{sender}, [][20]byte{addr}, [][4]byte{sel}, flags, allTraced)
	}
	tracePlan := func(flags uint32, _ bool) ([][]uint64, bool) {
		return BuildFrameClauses([][20]byte{sender}, [][20]byte{addr}, [][4]byte{sel}, false, flags)
	}
	xferPlan := func(flags uint32, _ bool) ([][]uint64, bool) {
		return BuildFrameClauses([][20]byte{sender}, [][20]byte{addr}, nil, true, flags)
	}
	for name, plan := range map[string]ClausePlanFunc{
		"logs": logPlan, "txs": txPlan, "traces": tracePlan, "transfers": xferPlan,
	} {
		for _, desc := range []bool{false, true} {
			got, _, hasMore, ok := eng.QueryCandidatesBatchPlanChecked(plan, 0, 8, desc, name == "traces" || name == "transfers", 64, getHash)
			if !ok || hasMore {
				t.Fatalf("%s desc=%v: ok=%v hasMore=%v", name, desc, ok, hasMore)
			}
			want := wantAsc
			if desc {
				want = wantDesc
			}
			if len(got) != len(want) {
				t.Fatalf("%s desc=%v: got %+v want %+v", name, desc, got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("%s desc=%v: mismatch at %d: got %+v want %+v", name, desc, i, got[i], want[i])
				}
			}
		}
	}

	// Reorg at live block 5 rolls back to block 4 WITHOUT deleting the CDN snapshot!
	hashes[5] = testHash(5, 2)
	next, err = eng.Reconcile(5, getHash)
	if err != nil || next != 5 {
		t.Fatalf("boundary reorg failed: next=%d err=%v", next, err)
	}
	if lo, hi, ok := eng.IndexedRange(); !ok || lo != 0 || hi != 4 {
		t.Fatalf("CDN snapshot should survive boundary reorg: lo=%d hi=%d ok=%v", lo, hi, ok)
	}

	// Conflicting upstream hash at anchor block 4 must reject read & reset on Reconcile!
	hashes[4] = testHash(4, 9)
	if _, _, _, ok := eng.QueryCandidatesBatchPlanChecked(logPlan, 0, 4, false, false, 64, getHash); ok {
		t.Fatalf("conflicting hash at anchor block 4 must fail closed")
	}
	next, err = eng.Reconcile(4, getHash)
	if err != nil || next != 0 {
		t.Fatalf("fork below CDN anchor must reset cleanly: next=%d err=%v", next, err)
	}
}

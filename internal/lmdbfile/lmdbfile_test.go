package lmdbfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// expected mirrors testdata/<case>/expected.json, written by testdata/gen.py
// from liblmdb itself (py-lmdb env.info()/readers() and mdb_stat -ef).
type expected struct {
	LMDBVersion   string `json:"lmdb_version"`
	PageSize      uint32 `json:"page_size"`
	MapSize       uint64 `json:"map_size"`
	LastPage      uint64 `json:"last_page"`
	LastTxnID     uint64 `json:"last_txn_id"`
	MaxReaders    int    `json:"max_readers"`
	NumReaders    int    `json:"num_readers"`
	ActiveReaders int    `json:"active_readers"`
	DataFileSize  int64  `json:"data_file_size"`
	Readers       []struct {
		PID   uint32  `json:"pid"`
		TxnID *uint64 `json:"txnid"`
	} `json:"readers"`
	MDBStat struct {
		PageSize     uint32 `json:"page_size"`
		MapSize      uint64 `json:"map_size"`
		LastPage     uint64 `json:"last_page"`
		LastTxnID    uint64 `json:"last_txn_id"`
		MaxReaders   int    `json:"max_readers"`
		FreeDepth    uint16 `json:"free_depth"`
		FreeBranch   uint64 `json:"free_branch"`
		FreeLeaf     uint64 `json:"free_leaf"`
		FreeOverflow uint64 `json:"free_overflow"`
		FreeEntries  uint64 `json:"free_entries"`
	} `json:"mdb_stat"`
}

func loadExpected(t *testing.T, dir string) expected {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var e expected
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func amd64Layout(t *testing.T) LockLayout {
	t.Helper()
	l, err := LayoutFor("amd64")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestFixturesAgainstLiblmdb(t *testing.T) {
	for _, name := range []string{"lagging", "idle"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join("testdata", name)
			e := loadExpected(t, dir)

			m, err := ReadMetaFile(filepath.Join(dir, "data.mdb"))
			if err != nil {
				t.Fatal(err)
			}
			checks := []struct {
				what      string
				got, want uint64
			}{
				{"page size", uint64(m.PageSize), uint64(e.PageSize)},
				{"page size (mdb_stat)", uint64(m.PageSize), uint64(e.MDBStat.PageSize)},
				{"map size", m.MapSize, e.MapSize},
				{"map size (mdb_stat)", m.MapSize, e.MDBStat.MapSize},
				{"last page", m.LastPage, e.LastPage},
				{"last page (mdb_stat)", m.LastPage, e.MDBStat.LastPage},
				{"txn id", m.TxnID, e.LastTxnID},
				{"txn id (mdb_stat)", m.TxnID, e.MDBStat.LastTxnID},
				{"free depth", uint64(m.Free.Depth), uint64(e.MDBStat.FreeDepth)},
				{"free branch pages", m.Free.BranchPages, e.MDBStat.FreeBranch},
				{"free leaf pages", m.Free.LeafPages, e.MDBStat.FreeLeaf},
				{"free overflow pages", m.Free.OverflowPages, e.MDBStat.FreeOverflow},
				{"free entries", m.Free.Entries, e.MDBStat.FreeEntries},
				{"used bytes", m.UsedBytes(), uint64(e.DataFileSize)},
			}
			for _, c := range checks {
				if c.got != c.want {
					t.Errorf("%s: got %d, want %d", c.what, c.got, c.want)
				}
			}

			rt, err := ReadReaderTableFile(filepath.Join(dir, "lock.mdb"), amd64Layout(t))
			if err != nil {
				t.Fatal(err)
			}
			if rt.TxnID != e.LastTxnID {
				t.Errorf("lock txn id: got %d, want %d", rt.TxnID, e.LastTxnID)
			}
			if rt.MaxReaders != e.MaxReaders || rt.MaxReaders != e.MDBStat.MaxReaders {
				t.Errorf("max readers: got %d, want %d", rt.MaxReaders, e.MaxReaders)
			}
			if rt.NumReaders != e.NumReaders {
				t.Errorf("num readers: got %d, want %d", rt.NumReaders, e.NumReaders)
			}
			if rt.ActiveCount() != e.ActiveReaders {
				t.Errorf("active readers: got %d, want %d", rt.ActiveCount(), e.ActiveReaders)
			}
			if len(rt.Readers) != len(e.Readers) {
				t.Fatalf("readers: got %d, want %d", len(rt.Readers), len(e.Readers))
			}
			var wantOldest *uint64
			for i, r := range rt.Readers {
				w := e.Readers[i]
				if r.PID != w.PID {
					t.Errorf("reader %d pid: got %d, want %d", i, r.PID, w.PID)
				}
				switch {
				case w.TxnID == nil && r.TxnID != InvalidTxnID:
					t.Errorf("reader %d: got txn %d, want idle", i, r.TxnID)
				case w.TxnID != nil && r.TxnID != *w.TxnID:
					t.Errorf("reader %d txn: got %d, want %d", i, r.TxnID, *w.TxnID)
				}
				if w.TxnID != nil && (wantOldest == nil || *w.TxnID < *wantOldest) {
					wantOldest = w.TxnID
				}
			}
			var wantLag uint64
			if wantOldest != nil {
				wantLag = e.LastTxnID - *wantOldest
			}
			if got := rt.OldestLag(); got != wantLag {
				t.Errorf("oldest lag: got %d, want %d", got, wantLag)
			}
		})
	}
}

// Synthetic meta pages, for cases liblmdb will not produce on demand.

type metaSpec struct {
	pgno, txnid, lastPage uint64
	pageSize              uint32
	magic                 uint32
	version               uint32
	flags                 uint16
	freeLeaf              uint64
	freeOverflow          uint64
	freeDepth             uint16
}

func (s metaSpec) bytes() []byte {
	b := make([]byte, s.pageSize)
	le.PutUint64(b[0:], s.pgno)
	le.PutUint16(b[10:], s.flags)
	m := b[pageHeaderSize:]
	le.PutUint32(m[0:], s.magic)
	le.PutUint32(m[4:], s.version)
	le.PutUint64(m[16:], 1<<30)
	le.PutUint32(m[24:], s.pageSize) // FREE_DBI md_pad
	le.PutUint16(m[24+6:], s.freeDepth)
	le.PutUint64(m[24+16:], s.freeLeaf)
	le.PutUint64(m[24+24:], s.freeOverflow)
	le.PutUint64(m[24+32:], s.txnid) // free entries: make it distinguishable
	le.PutUint64(m[120:], s.lastPage)
	le.PutUint64(m[128:], s.txnid)
	return b
}

func goodMeta(pgno, txnid uint64) metaSpec {
	return metaSpec{pgno: pgno, txnid: txnid, lastPage: 100, pageSize: 4096, magic: Magic, version: 1, flags: pageFlagMeta}
}

func file(pages ...metaSpec) *bytes.Reader {
	var buf []byte
	for _, p := range pages {
		buf = append(buf, p.bytes()...)
	}
	return bytes.NewReader(buf)
}

func TestReadMetaPicksNewest(t *testing.T) {
	m, err := ReadMeta(file(goodMeta(0, 10), goodMeta(1, 11)))
	if err != nil || m.TxnID != 11 || m.Index != 1 || m.Free.Entries != 11 {
		t.Fatalf("got %+v, %v; want meta 1 (txn 11)", m, err)
	}
	m, err = ReadMeta(file(goodMeta(0, 12), goodMeta(1, 11)))
	if err != nil || m.TxnID != 12 || m.Index != 0 {
		t.Fatalf("got %+v, %v; want meta 0 (txn 12)", m, err)
	}
}

func TestReadMetaNeedsBothPages(t *testing.T) {
	// liblmdb's mdb_env_read_header refuses an environment with one bad meta
	// page; so does ReadMeta, instead of falling back to the other page.
	bad0 := goodMeta(0, 99)
	bad0.magic = 0xdeadbeef
	bad1 := goodMeta(1, 99)
	bad1.flags = 0x02 // a leaf page, not a meta page
	for name, f := range map[string]*bytes.Reader{
		"meta 0 bad": file(bad0, goodMeta(1, 11)),
		"meta 1 bad": file(goodMeta(0, 10), bad1),
	} {
		if m, err := ReadMeta(f); !errors.Is(err, ErrNoValidMeta) {
			t.Errorf("%s: got %+v, %v; want ErrNoValidMeta", name, m, err)
		}
	}
	// Non-4K page size (from meta 0) is honoured for meta 1.
	a, b := goodMeta(0, 4), goodMeta(1, 5)
	a.pageSize, b.pageSize = 16384, 16384
	if m, err := ReadMeta(file(a, b)); err != nil || m.TxnID != 5 || m.PageSize != 16384 {
		t.Fatalf("16k pages: got %+v, %v", m, err)
	}
}

func TestReadMetaRejects(t *testing.T) {
	cases := map[string]func(*metaSpec){
		"magic":            func(s *metaSpec) { s.magic = 1 },
		"version":          func(s *metaSpec) { s.version = 2 },
		"flags":            func(s *metaSpec) { s.flags = 0 },
		"page size":        func(s *metaSpec) { s.pageSize = 4096 + 512 },
		"last page 0":      func(s *metaSpec) { s.lastPage = 0 },
		"last page in map": func(s *metaSpec) { s.lastPage = 1 << 18 }, // map is 1 GiB = 2^18 pages
		"last page huge":   func(s *metaSpec) { s.lastPage = 1<<64 - 1 },
		"tree pages":       func(s *metaSpec) { s.freeLeaf = 102 }, // 101 pages exist (0..100)
		"tree pages sum":   func(s *metaSpec) { s.freeLeaf, s.freeOverflow = 60, 60 },
		"tree overflow":    func(s *metaSpec) { s.freeLeaf, s.freeOverflow = 1<<63, 1<<63 },
		"tree depth":       func(s *metaSpec) { s.freeDepth = 65 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			a, b := goodMeta(0, 1), goodMeta(1, 2)
			mutate(&a)
			mutate(&b)
			if _, err := ReadMeta(file(a, b)); !errors.Is(err, ErrNoValidMeta) {
				t.Fatalf("got %v, want ErrNoValidMeta", err)
			}
		})
	}
	if _, err := ReadMeta(bytes.NewReader(make([]byte, 100))); err == nil {
		t.Fatal("short file: want error")
	}
	if _, err := ReadMetaFile(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: got %v", err)
	}
}

func TestMetaPageNumberMustMatchOffset(t *testing.T) {
	swapped := goodMeta(1, 10) // claims to be page 1 but sits at offset 0
	if _, err := ReadMeta(file(swapped, goodMeta(1, 11))); err == nil || !strings.Contains(err.Error(), "page number") {
		t.Fatalf("got %v", err)
	}
}

// stagedReader serves a different file content on each ReadAt call (the
// last one repeats), like a file being written between our reads. A nil
// stage fails the call with an I/O error.
type stagedReader struct {
	stages [][]byte
	calls  int
}

var errIO = errors.New("injected I/O error")

func (r *stagedReader) ReadAt(p []byte, off int64) (int, error) {
	st := r.stages[min(r.calls, len(r.stages)-1)]
	r.calls++
	if st == nil {
		return 0, errIO
	}
	return bytes.NewReader(st).ReadAt(p, off)
}

func metaFile(t0, t1 uint64) []byte {
	b, _ := io.ReadAll(file(goodMeta(0, t0), goodMeta(1, t1)))
	return b
}

func TestReadMetaConcurrentCommits(t *testing.T) {
	// Each ReadMeta pass makes 2 ReadAt calls (meta 0, then meta 1).
	t.Run("mixed read is retried", func(t *testing.T) {
		// Pass 1 sees meta 0 of txn 10 and meta 1 of txn 13 (a commit in
		// between); pass 2 sees 12/13; pass 3 sees 12/13 again: accepted.
		r := &stagedReader{stages: [][]byte{metaFile(10, 11), metaFile(12, 13), metaFile(12, 13)}}
		m, err := ReadMeta(r)
		if err != nil || m.TxnID != 13 {
			t.Fatalf("got %+v, %v", m, err)
		}
		if r.calls != 6 {
			t.Fatalf("ReadAt calls: %d, want 6", r.calls)
		}
	})
	t.Run("never stable", func(t *testing.T) {
		var stages [][]byte
		for i := uint64(0); i < 2*MetaReadAttempts; i++ {
			stages = append(stages, metaFile(2*i, 2*i+1))
		}
		if _, err := ReadMeta(&stagedReader{stages: stages}); !errors.Is(err, ErrUnstable) {
			t.Fatalf("got %v, want ErrUnstable", err)
		}
	})
	t.Run("I/O error on meta 1 is not a fallback to meta 0", func(t *testing.T) {
		// meta 0 (txn 10) reads fine, meta 1 (txn 11, the newest) fails.
		r := &stagedReader{stages: [][]byte{metaFile(10, 11), nil}}
		if m, err := ReadMeta(r); !errors.Is(err, errIO) {
			t.Fatalf("got %+v, %v; want the I/O error", m, err)
		}
	})
}

func TestLayouts(t *testing.T) {
	amd, _ := LayoutFor("amd64")
	if amd.txnIDOffset() != 48 || amd.numReadersOffset() != 56 || amd.wmutexOffset() != 64 || amd.readersOffset() != 128 {
		t.Errorf("amd64 offsets: %d %d %d %d", amd.txnIDOffset(), amd.numReadersOffset(), amd.wmutexOffset(), amd.readersOffset())
	}
	arm, _ := LayoutFor("arm64")
	if arm.txnIDOffset() != 56 || arm.numReadersOffset() != 64 || arm.wmutexOffset() != 128 || arm.readersOffset() != 192 {
		t.Errorf("arm64 offsets: %d %d %d %d", arm.txnIDOffset(), arm.numReadersOffset(), arm.wmutexOffset(), arm.readersOffset())
	}
	if _, err := LayoutFor("riscv64"); err == nil {
		t.Error("riscv64: want error")
	}
}

func syntheticLock(l LockLayout, slots int, txnid uint64, readers []Reader) []byte {
	b := make([]byte, l.readersOffset()+slots*readerSize)
	le.PutUint32(b[0:], Magic)
	le.PutUint32(b[4:], l.Format)
	le.PutUint64(b[l.txnIDOffset():], txnid)
	le.PutUint32(b[rmutexOffset+glibcMutexKindOffset:], GlibcRobustSharedMutexKind)
	le.PutUint32(b[l.wmutexOffset()+glibcMutexKindOffset:], GlibcRobustSharedMutexKind)
	n := 0
	for _, r := range readers {
		s := b[l.readersOffset()+r.Slot*readerSize:]
		le.PutUint64(s[0:], r.TxnID)
		le.PutUint32(s[readerPIDOffset:], r.PID)
		le.PutUint64(s[readerTIDOffset:], r.TID)
		n = max(n, r.Slot+1)
	}
	le.PutUint32(b[l.numReadersOffset():], uint32(n))
	return b
}

func TestParseReaderTableSynthetic(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			l, _ := LayoutFor(arch)
			buf := syntheticLock(l, 8, 1000, []Reader{
				{Slot: 0, TxnID: 1000, PID: 1, TID: 7},
				{Slot: 1, TxnID: InvalidTxnID, PID: 1, TID: 8}, // idle
				{Slot: 2, TxnID: 0, PID: 0},                    // released
				{Slot: 3, TxnID: 900, PID: 40, TID: 9},         // stuck
			})
			rt, err := ParseReaderTable(buf, l)
			if err != nil {
				t.Fatal(err)
			}
			if rt.MaxReaders != 8 || rt.NumReaders != 4 || rt.Claimed() != 3 || rt.ActiveCount() != 2 {
				t.Fatalf("got %+v", rt)
			}
			if o, ok := rt.Oldest(); !ok || o.Slot != 3 || o.PID != 40 || rt.OldestLag() != 100 {
				t.Fatalf("oldest: %+v %v lag %d", o, ok, rt.OldestLag())
			}
		})
	}
}

func TestDeadReaderSlotStillPins(t *testing.T) {
	// A process that died inside a read transaction leaves its slot behind;
	// until liblmdb clears it, the snapshot still blocks page reuse. Its PID
	// (from another namespace) is not checked, so it is counted.
	l, _ := LayoutFor("amd64")
	dead := Reader{Slot: 5, TxnID: 10, PID: 4_000_000, TID: 1}
	rt, err := ReadReaderTable(bytes.NewReader(syntheticLock(l, 8, 5000, []Reader{
		{Slot: 0, TxnID: 5000, PID: 1, TID: 7}, dead,
	})), int64(l.readersOffset()+8*readerSize), l)
	if err != nil {
		t.Fatal(err)
	}
	if rt.ActiveCount() != 2 || rt.Claimed() != 2 || rt.OldestLag() != 4990 {
		t.Fatalf("got %+v, lag %d", rt, rt.OldestLag())
	}
	if o, _ := rt.Oldest(); o != dead {
		t.Fatalf("oldest %+v, want the dead slot", o)
	}
}

func TestParseReaderTableRejects(t *testing.T) {
	l, _ := LayoutFor("amd64")
	good := syntheticLock(l, 4, 1, nil)
	mut := func(f func(b []byte)) []byte { b := bytes.Clone(good); f(b); return b }

	for name, buf := range map[string][]byte{
		"magic":        mut(func(b []byte) { le.PutUint32(b[0:], 1) }),
		"format":       mut(func(b []byte) { le.PutUint32(b[4:], 0x20001) }),
		"num readers":  mut(func(b []byte) { le.PutUint32(b[l.numReadersOffset():], 5) }),
		"short":        good[:100],
		"ragged size":  append(bytes.Clone(good), 0),
		"musl rmutex":  mut(func(b []byte) { le.PutUint32(b[rmutexOffset+glibcMutexKindOffset:], 0) }),
		"wmutex kind":  mut(func(b []byte) { le.PutUint32(b[l.wmutexOffset()+glibcMutexKindOffset:], 0x80) }),
		"header pad":   mut(func(b []byte) { b[l.numReadersOffset()+5] = 1 }),
		"wmutex pad":   mut(func(b []byte) { b[l.readersOffset()-1] = 1 }),
		"slot padding": syntheticLock(l, 4, 1, []Reader{{Slot: 0, TxnID: 1, PID: 1, TID: 1 << 40}}),
	} {
		if name == "slot padding" {
			// TID written one field too early: lands in the pid/tid gap.
			le.PutUint32(buf[l.readersOffset()+readerPIDOffset+4:], 7)
		}
		if _, err := ParseReaderTable(buf, l); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if _, err := ParseReaderTable(good, LockLayout{}); err == nil {
		t.Error("zero layout: want error")
	}
	// An arm64 lock file read with the amd64 layout must not parse.
	arm, _ := LayoutFor("arm64")
	if _, err := ParseReaderTable(syntheticLock(arm, 4, 1, []Reader{{Slot: 0, TxnID: 1, PID: 1}}), l); err == nil {
		t.Error("arm64 file with amd64 layout: want error")
	}
	if rt, err := ParseReaderTable(good, l); err != nil || rt.OldestLag() != 0 || rt.ActiveCount() != 0 {
		t.Errorf("empty table: %+v %v", rt, err)
	}
}

func TestReadReaderTableConcurrent(t *testing.T) {
	l, _ := LayoutFor("amd64")
	size := int64(l.readersOffset() + 8*readerSize)
	at := func(txn uint64, readers ...Reader) []byte { return syntheticLock(l, 8, txn, readers) }
	r0 := Reader{Slot: 0, TxnID: 100, PID: 1, TID: 1}
	r1 := Reader{Slot: 1, TxnID: 103, PID: 1, TID: 2}

	// Each attempt is 2 ReadAt calls: the whole file, then the header.
	t.Run("header moved on: last header wins", func(t *testing.T) {
		r := &stagedReader{stages: [][]byte{at(100, r0), at(105, r0)}}
		rt, err := ReadReaderTable(r, size, l)
		if err != nil || rt.TxnID != 105 || rt.OldestLag() != 5 {
			t.Fatalf("got %+v, %v", rt, err)
		}
	})
	t.Run("slot newer than header is retried", func(t *testing.T) {
		// Torn copy: header says 100, but a slot already holds 103, and the
		// re-read header still says 100. Next attempt is consistent.
		torn := at(100, r0, r1)
		r := &stagedReader{stages: [][]byte{torn, torn, at(103, r0, r1), at(103, r0, r1)}}
		rt, err := ReadReaderTable(r, size, l)
		if err != nil || rt.TxnID != 103 || rt.ActiveCount() != 2 || r.calls != 4 {
			t.Fatalf("got %+v, %v after %d calls", rt, err, r.calls)
		}
	})
	t.Run("claimed slots changed is retried", func(t *testing.T) {
		r := &stagedReader{stages: [][]byte{at(100, r0), at(100, r0, r1), at(103, r0, r1), at(103, r0, r1)}}
		rt, err := ReadReaderTable(r, size, l)
		if err != nil || rt.NumReaders != 2 {
			t.Fatalf("got %+v, %v", rt, err)
		}
	})
	t.Run("never consistent", func(t *testing.T) {
		torn := at(100, r0, r1)
		if _, err := ReadReaderTable(&stagedReader{stages: [][]byte{torn}}, size, l); !errors.Is(err, ErrUnstable) {
			t.Fatalf("got %v, want ErrUnstable", err)
		}
	})
	t.Run("I/O error", func(t *testing.T) {
		if _, err := ReadReaderTable(&stagedReader{stages: [][]byte{at(100, r0), nil}}, size, l); !errors.Is(err, errIO) {
			t.Fatalf("got %v, want the I/O error", err)
		}
	})
	t.Run("implausible size", func(t *testing.T) {
		if _, err := ReadReaderTable(bytes.NewReader(nil), 1<<30, l); err == nil {
			t.Fatal("want error")
		}
	})
}

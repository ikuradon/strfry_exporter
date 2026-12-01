package lmdbfile

import (
	"bytes"
	"encoding/json"
	"errors"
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

func TestReadMetaSurvivesOneBadPage(t *testing.T) {
	bad := goodMeta(0, 99)
	bad.magic = 0xdeadbeef
	m, err := ReadMeta(file(bad, goodMeta(1, 11)))
	if err != nil || m.TxnID != 11 {
		t.Fatalf("bad meta 0: got %+v, %v", m, err)
	}

	// meta 0 unreadable and an unusual page size: meta 1 is still found.
	bad16k := goodMeta(0, 99)
	bad16k.pageSize, bad16k.version = 16384, 7
	ok16k := goodMeta(1, 5)
	ok16k.pageSize = 16384
	m, err = ReadMeta(file(bad16k, ok16k))
	if err != nil || m.TxnID != 5 || m.PageSize != 16384 {
		t.Fatalf("16k pages: got %+v, %v", m, err)
	}

	bad1 := goodMeta(1, 99)
	bad1.flags = 0x02 // a leaf page, not a meta page
	m, err = ReadMeta(file(goodMeta(0, 10), bad1))
	if err != nil || m.TxnID != 10 {
		t.Fatalf("bad meta 1: got %+v, %v", m, err)
	}
}

func TestReadMetaRejects(t *testing.T) {
	cases := map[string]func(*metaSpec){
		"magic":     func(s *metaSpec) { s.magic = 1 },
		"version":   func(s *metaSpec) { s.version = 2 },
		"flags":     func(s *metaSpec) { s.flags = 0 },
		"page size": func(s *metaSpec) { s.pageSize = 4096 + 512 },
		"last page": func(s *metaSpec) { s.lastPage = 0 },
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
	if _, err := ReadMeta(bytes.NewReader(make([]byte, 100))); !errors.Is(err, ErrNoValidMeta) {
		t.Fatalf("short file: got %v", err)
	}
	if _, err := ReadMetaFile(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: got %v", err)
	}
}

func TestMetaPageNumberMustMatchOffset(t *testing.T) {
	swapped := goodMeta(1, 10) // claims to be page 1 but sits at offset 0
	if _, err := readMetaAt(file(swapped), 0, 0); err == nil || !strings.Contains(err.Error(), "page number") {
		t.Fatalf("got %v", err)
	}
}

func TestLayouts(t *testing.T) {
	amd, _ := LayoutFor("amd64")
	if amd.txnIDOffset() != 48 || amd.numReadersOffset() != 56 || amd.readersOffset() != 128 {
		t.Errorf("amd64 offsets: %d %d %d", amd.txnIDOffset(), amd.numReadersOffset(), amd.readersOffset())
	}
	arm, _ := LayoutFor("arm64")
	if arm.txnIDOffset() != 56 || arm.numReadersOffset() != 64 || arm.readersOffset() != 192 {
		t.Errorf("arm64 offsets: %d %d %d", arm.txnIDOffset(), arm.numReadersOffset(), arm.readersOffset())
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
			if rt.MaxReaders != 8 || rt.NumReaders != 4 || len(rt.Readers) != 3 || rt.ActiveCount() != 2 {
				t.Fatalf("got %+v", rt)
			}
			if o, ok := rt.Oldest(); !ok || o.Slot != 3 || o.PID != 40 || rt.OldestLag() != 100 {
				t.Fatalf("oldest: %+v %v lag %d", o, ok, rt.OldestLag())
			}
		})
	}
}

func TestParseReaderTableRejects(t *testing.T) {
	l := LockLayout{MutexSize: 40, Format: DefaultLockFormat}
	good := syntheticLock(l, 4, 1, nil)

	badMagic := bytes.Clone(good)
	le.PutUint32(badMagic[0:], 1)
	badFormat := bytes.Clone(good)
	le.PutUint32(badFormat[4:], 0x20001)
	tooMany := bytes.Clone(good)
	le.PutUint32(tooMany[l.numReadersOffset():], 5)

	for name, buf := range map[string][]byte{
		"magic": badMagic, "format": badFormat, "num readers": tooMany, "short": good[:100],
	} {
		if _, err := ParseReaderTable(buf, l); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if _, err := ParseReaderTable(good, LockLayout{}); err == nil {
		t.Error("zero layout: want error")
	}
	if rt, err := ParseReaderTable(good, l); err != nil || rt.OldestLag() != 0 || rt.ActiveCount() != 0 {
		t.Errorf("empty table: %+v %v", rt, err)
	}
}

// Package lmdbfile reads LMDB bookkeeping straight from the files of an
// environment, without linking liblmdb and without taking a reader slot or
// any lock.
//
// strfry's relay, router and bot open the same LMDB environment and register
// themselves in its reader table, which only works when they share a PID
// namespace. A process that only pread()s the meta pages of data.mdb and the
// reader table of lock.mdb needs neither, so it can live in its own container
// and cannot keep old snapshots alive (which would grow the database).
//
// Only 64-bit little-endian builds of LMDB 0.9.x (data format version 1) are
// supported. Everything read is validated, and anything unexpected is
// reported as an error instead of a wrong number.
package lmdbfile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// Magic is the LMDB magic number found in meta pages and in lock.mdb.
const Magic = 0xBEEFC0DE

// DataVersion is the data.mdb format version this package understands.
const DataVersion = 1

// InvalidTxnID marks a reader slot that holds no snapshot.
const InvalidTxnID = ^uint64(0)

const (
	pageHeaderSize = 16   // pgno(8) pad(2) flags(2) lower(2) upper(2)
	pageFlagMeta   = 0x08 // P_META
	dbRecordSize   = 48   // MDB_db
	metaSize       = 136  // MDB_meta: magic version address mapsize dbs[2] last_pg txnid

	minPageSize  = 512
	maxPageSize  = 1 << 16
	maxTreeDepth = 64 // far beyond any real B-tree; just a sanity bound
)

var le = binary.LittleEndian

// ErrNoValidMeta means neither meta page passed validation.
var ErrNoValidMeta = errors.New("lmdbfile: no valid meta page")

// DBStat is an MDB_db record as stored in a meta page.
type DBStat struct {
	Pad           uint32 // for the free-list DB this holds the page size
	Flags         uint16
	Depth         uint16
	BranchPages   uint64
	LeafPages     uint64
	OverflowPages uint64
	Entries       uint64
	Root          uint64
}

// Meta is the content of the current (newest) LMDB meta page.
type Meta struct {
	PageSize uint32
	MapSize  uint64
	Free     DBStat // FREE_DBI: the tree of pages freed by past transactions
	Main     DBStat // MAIN_DBI: the tree holding named sub-databases
	LastPage uint64 // highest page number in use
	TxnID    uint64 // ID of the last committed write transaction
	Index    int    // which meta page (0 or 1) was newest
}

// UsedBytes is the size of the used part of the map: (LastPage+1)*PageSize.
func (m Meta) UsedBytes() uint64 {
	return (m.LastPage + 1) * uint64(m.PageSize)
}

// ReadMetaFile reads the newest meta page of a data.mdb file (see ReadMeta).
func ReadMetaFile(path string) (Meta, error) {
	f, err := os.Open(path)
	if err != nil {
		return Meta{}, err
	}
	defer f.Close()
	return ReadMeta(f)
}

// MetaReadAttempts bounds how often ReadMeta reads the meta pages while
// looking for two identical consecutive reads.
const MetaReadAttempts = 5

// ErrUnstable means the meta pages kept changing between reads (a writer
// committed in between every time), so no consistent value was found.
var ErrUnstable = errors.New("lmdbfile: meta pages changed between reads")

// ReadMeta reads the newest meta page from r (the content of data.mdb).
//
// Rules, in order:
//
//   - Both meta pages are read, then read again; the result is used only when
//     the two reads are byte-for-byte identical. Otherwise it reads again, up to
//     MetaReadAttempts reads, and then fails with ErrUnstable. This keeps a
//     commit landing in the middle of a read from mixing two states.
//   - Any I/O error fails the whole read. There is no fallback to the other
//     page: that could return an older transaction ID and make the
//     write-transaction counter go backwards.
//   - Both meta pages must be valid, as liblmdb's mdb_env_read_header requires
//     when it opens an environment. There is no fallback to a single valid
//     page either.
//   - Of the two, the page with the higher transaction ID is used, as in
//     mdb_env_pick_meta.
func ReadMeta(r io.ReaderAt) (Meta, error) {
	var prev []byte
	for range MetaReadAttempts {
		raw, err := readMetaPages(r)
		if err != nil {
			return Meta{}, err
		}
		if prev != nil && bytes.Equal(prev, raw) {
			return pickMeta(raw)
		}
		prev = raw
	}
	return Meta{}, ErrUnstable
}

const metaBytes = pageHeaderSize + metaSize

// readMetaPages returns the header+meta bytes of both meta pages, back to
// back. The page size comes from meta page 0.
func readMetaPages(r io.ReaderAt) ([]byte, error) {
	raw := make([]byte, 2*metaBytes)
	if _, err := r.ReadAt(raw[:metaBytes], 0); err != nil {
		return nil, fmt.Errorf("lmdbfile: read meta page 0: %w", err)
	}
	m0, err := parseMetaPage(raw[:metaBytes], 0, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: meta page 0: %v", ErrNoValidMeta, err)
	}
	if _, err := r.ReadAt(raw[metaBytes:], int64(m0.PageSize)); err != nil {
		return nil, fmt.Errorf("lmdbfile: read meta page 1: %w", err)
	}
	return raw, nil
}

func pickMeta(raw []byte) (Meta, error) {
	m0, err := parseMetaPage(raw[:metaBytes], 0, 0)
	if err != nil {
		return Meta{}, fmt.Errorf("%w: meta page 0: %v", ErrNoValidMeta, err)
	}
	m1, err := parseMetaPage(raw[metaBytes:], uint64(m0.PageSize), m0.PageSize)
	if err != nil {
		return Meta{}, fmt.Errorf("%w: meta page 1: %v", ErrNoValidMeta, err)
	}
	if m1.TxnID > m0.TxnID {
		m1.Index = 1
		return m1, nil
	}
	return m0, nil
}

func parseMetaPage(buf []byte, off uint64, wantPageSize uint32) (Meta, error) {
	if len(buf) < pageHeaderSize+metaSize {
		return Meta{}, errors.New("short meta page")
	}
	flags := le.Uint16(buf[10:12])
	if flags&pageFlagMeta == 0 {
		return Meta{}, fmt.Errorf("page flags %#x: not a meta page", flags)
	}
	b := buf[pageHeaderSize:]
	if magic := le.Uint32(b[0:4]); magic != Magic {
		return Meta{}, fmt.Errorf("bad magic %#x", magic)
	}
	if v := le.Uint32(b[4:8]); v != DataVersion {
		return Meta{}, fmt.Errorf("unsupported data version %d", v)
	}
	m := Meta{
		MapSize:  le.Uint64(b[16:24]),
		Free:     parseDBStat(b[24 : 24+dbRecordSize]),
		Main:     parseDBStat(b[24+dbRecordSize : 24+2*dbRecordSize]),
		LastPage: le.Uint64(b[120:128]),
		TxnID:    le.Uint64(b[128:136]),
	}
	m.PageSize = m.Free.Pad
	if m.PageSize < minPageSize || m.PageSize > maxPageSize || m.PageSize&(m.PageSize-1) != 0 {
		return Meta{}, fmt.Errorf("implausible page size %d", m.PageSize)
	}
	if wantPageSize != 0 && m.PageSize != wantPageSize {
		return Meta{}, fmt.Errorf("page size %d, expected %d", m.PageSize, wantPageSize)
	}
	if pgno := le.Uint64(buf[0:8]); off%uint64(m.PageSize) != 0 || pgno != off/uint64(m.PageSize) {
		return Meta{}, fmt.Errorf("page number %d does not match offset %d", pgno, off)
	}
	// Meta pages 0 and 1 always exist. Everything in use must fit in the map,
	// without overflowing 64 bits on the way.
	psize := uint64(m.PageSize)
	if m.LastPage < 1 || m.LastPage >= m.MapSize/psize {
		return Meta{}, fmt.Errorf("last page %d outside a map of %d pages", m.LastPage, m.MapSize/psize)
	}
	for _, db := range []struct {
		name string
		st   DBStat
	}{{"free", m.Free}, {"main", m.Main}} {
		total := m.LastPage + 1 // < 2^55: MapSize/psize with psize >= 512
		b, l, o := db.st.BranchPages, db.st.LeafPages, db.st.OverflowPages
		if b > total || l > total || o > total || b+l+o > total || db.st.Depth > maxTreeDepth {
			return Meta{}, fmt.Errorf("implausible %s tree: depth %d, %d+%d+%d pages, last page %d",
				db.name, db.st.Depth, db.st.BranchPages, db.st.LeafPages, db.st.OverflowPages, m.LastPage)
		}
	}
	return m, nil
}

func parseDBStat(b []byte) DBStat {
	return DBStat{
		Pad:           le.Uint32(b[0:4]),
		Flags:         le.Uint16(b[4:6]),
		Depth:         le.Uint16(b[6:8]),
		BranchPages:   le.Uint64(b[8:16]),
		LeafPages:     le.Uint64(b[16:24]),
		OverflowPages: le.Uint64(b[24:32]),
		Entries:       le.Uint64(b[32:40]),
		Root:          le.Uint64(b[40:48]),
	}
}

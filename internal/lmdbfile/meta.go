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

	minPageSize = 512
	maxPageSize = 1 << 16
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

// ReadMetaFile reads the newest valid meta page of a data.mdb file.
func ReadMetaFile(path string) (Meta, error) {
	f, err := os.Open(path)
	if err != nil {
		return Meta{}, err
	}
	defer f.Close()
	return ReadMeta(f)
}

// ReadMeta reads the newest valid meta page from r (the content of data.mdb).
//
// Like mdb_env_pick_meta, it picks the meta page with the higher transaction
// ID. A torn or otherwise invalid meta page is skipped as long as the other
// one is valid.
func ReadMeta(r io.ReaderAt) (Meta, error) {
	m0, err0 := readMetaAt(r, 0, 0)

	// The page size is only known from a meta page. Meta page 1 starts one
	// page in; if meta 0 is unreadable, try the plausible sizes.
	sizes := []uint32{4096, 8192, 16384, 32768, 65536, 2048, 1024, 512}
	if err0 == nil {
		sizes = []uint32{m0.PageSize}
	}
	var (
		m1   Meta
		err1 = ErrNoValidMeta
	)
	for _, ps := range sizes {
		if m1, err1 = readMetaAt(r, int64(ps), ps); err1 == nil {
			m1.Index = 1
			break
		}
	}

	switch {
	case err0 != nil && err1 != nil:
		return Meta{}, fmt.Errorf("%w: meta0: %v; meta1: %v", ErrNoValidMeta, err0, err1)
	case err0 != nil:
		return m1, nil
	case err1 != nil:
		return m0, nil
	case m1.TxnID > m0.TxnID:
		return m1, nil
	default:
		return m0, nil
	}
}

// readMetaAt parses the meta page starting at off. If wantPageSize is not
// zero the page must declare that page size.
func readMetaAt(r io.ReaderAt, off int64, wantPageSize uint32) (Meta, error) {
	buf := make([]byte, pageHeaderSize+metaSize)
	if _, err := r.ReadAt(buf, off); err != nil {
		return Meta{}, fmt.Errorf("read at %d: %w", off, err)
	}
	return parseMetaPage(buf, uint64(off), wantPageSize)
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
	if pgno := le.Uint64(buf[0:8]); pgno*uint64(m.PageSize) != off {
		return Meta{}, fmt.Errorf("page number %d does not match offset %d", pgno, off)
	}
	if m.LastPage < 1 {
		return Meta{}, fmt.Errorf("implausible last page %d", m.LastPage)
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

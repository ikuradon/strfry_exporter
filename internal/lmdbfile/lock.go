package lmdbfile

import (
	"errors"
	"fmt"
	"os"
	"runtime"
)

// DefaultLockFormat is the mtb_format value written by liblmdb 0.9.x built
// with robust POSIX mutexes, as shipped by Debian bookworm (liblmdb0 0.9.24)
// and used by strfry in production.
const DefaultLockFormat = 0x00010001

const cacheLine = 64

// LockLayout describes where liblmdb puts things in lock.mdb. The layout
// depends on the size of pthread_mutex_t on the platform liblmdb was built
// for (MDB_txninfo embeds two of them).
type LockLayout struct {
	MutexSize int    // sizeof(pthread_mutex_t)
	Format    uint32 // expected mtb_format
}

// LayoutFor returns the lock layout of liblmdb on the given GOARCH, with the
// default lock format.
func LayoutFor(goarch string) (LockLayout, error) {
	switch goarch {
	case "amd64":
		return LockLayout{MutexSize: 40, Format: DefaultLockFormat}, nil
	case "arm64":
		return LockLayout{MutexSize: 48, Format: DefaultLockFormat}, nil
	default:
		return LockLayout{}, fmt.Errorf("lmdbfile: lock.mdb layout unknown on %s", goarch)
	}
}

// NativeLayout is LayoutFor(runtime.GOARCH). The exporter runs on the same
// host (and so the same architecture) as the strfry that wrote lock.mdb.
func NativeLayout() (LockLayout, error) { return LayoutFor(runtime.GOARCH) }

func roundUp(n, to int) int { return (n + to - 1) / to * to }

// MDB_txbody: magic(4) format(4) rmutex txnid(8, aligned) numreaders(4).
func (l LockLayout) txnIDOffset() int      { return roundUp(8+l.MutexSize, 8) }
func (l LockLayout) numReadersOffset() int { return l.txnIDOffset() + 8 }

// readersOffset: MDB_txbody and the write mutex are each padded to a cache
// line; the reader slots follow.
func (l LockLayout) readersOffset() int {
	return roundUp(l.numReadersOffset()+4, cacheLine) + roundUp(l.MutexSize, cacheLine)
}

// Each slot is MDB_rxbody {txnid(8) pid(4) tid(8, aligned)} padded to a
// cache line.
const (
	readerSize      = cacheLine
	readerPIDOffset = 8
	readerTIDOffset = 16
)

// Reader is one claimed slot of the reader table.
type Reader struct {
	Slot  int
	TxnID uint64 // InvalidTxnID when no snapshot is held
	PID   uint32 // in the PID namespace of the process that holds it
	TID   uint64
}

// Active reports whether the slot currently pins a snapshot.
func (r Reader) Active() bool { return r.PID != 0 && r.TxnID != InvalidTxnID }

// ReaderTable is the reader table of lock.mdb.
type ReaderTable struct {
	Format     uint32
	TxnID      uint64   // last committed write transaction, as seen by the lock file
	NumReaders int      // slots ever claimed (high-water mark, mti_numreaders)
	MaxReaders int      // slots that fit in the file
	Readers    []Reader // claimed slots (PID != 0) among the first NumReaders
}

// ActiveCount is the number of slots that currently pin a snapshot.
func (t ReaderTable) ActiveCount() int {
	n := 0
	for _, r := range t.Readers {
		if r.Active() {
			n++
		}
	}
	return n
}

// Oldest returns the active reader with the lowest transaction ID.
func (t ReaderTable) Oldest() (Reader, bool) {
	var (
		oldest Reader
		found  bool
	)
	for _, r := range t.Readers {
		if r.Active() && (!found || r.TxnID < oldest.TxnID) {
			oldest, found = r, true
		}
	}
	return oldest, found
}

// OldestLag is how many transactions the oldest active reader is behind the
// last committed one (0 when no reader is active).
func (t ReaderTable) OldestLag() uint64 {
	r, ok := t.Oldest()
	if !ok || r.TxnID > t.TxnID {
		return 0
	}
	return t.TxnID - r.TxnID
}

// ReadReaderTableFile reads and validates the reader table in lock.mdb.
func ReadReaderTableFile(path string, layout LockLayout) (ReaderTable, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return ReaderTable{}, err
	}
	return ParseReaderTable(buf, layout)
}

// ParseReaderTable parses the content of lock.mdb.
func ParseReaderTable(buf []byte, layout LockLayout) (ReaderTable, error) {
	if layout.MutexSize <= 0 {
		return ReaderTable{}, errors.New("lmdbfile: lock layout not set")
	}
	base := layout.readersOffset()
	if len(buf) < base {
		return ReaderTable{}, fmt.Errorf("lmdbfile: lock file too short (%d bytes)", len(buf))
	}
	if magic := le.Uint32(buf[0:4]); magic != Magic {
		return ReaderTable{}, fmt.Errorf("lmdbfile: lock file: bad magic %#x", magic)
	}
	t := ReaderTable{
		Format:     le.Uint32(buf[4:8]),
		TxnID:      le.Uint64(buf[layout.txnIDOffset():]),
		NumReaders: int(le.Uint32(buf[layout.numReadersOffset():])),
		MaxReaders: (len(buf) - base) / readerSize,
	}
	if t.Format != layout.Format {
		return ReaderTable{}, fmt.Errorf("lmdbfile: lock file format %#x, expected %#x (different liblmdb build?)", t.Format, layout.Format)
	}
	if t.NumReaders > t.MaxReaders {
		return ReaderTable{}, fmt.Errorf("lmdbfile: lock file claims %d readers but has room for %d", t.NumReaders, t.MaxReaders)
	}
	for i := 0; i < t.NumReaders; i++ {
		s := buf[base+i*readerSize:]
		r := Reader{
			Slot:  i,
			TxnID: le.Uint64(s[0:8]),
			PID:   le.Uint32(s[readerPIDOffset:]),
			TID:   le.Uint64(s[readerTIDOffset:]),
		}
		if r.PID != 0 {
			t.Readers = append(t.Readers, r)
		}
	}
	return t, nil
}

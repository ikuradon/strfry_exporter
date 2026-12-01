package lmdbfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
)

// DefaultLockFormat is the mtb_format value written by liblmdb 0.9.x built
// with robust POSIX mutexes, as shipped by Debian bookworm (liblmdb0 0.9.24)
// and used by strfry in production.
const DefaultLockFormat = 0x00010001

// GlibcRobustSharedMutexKind is glibc's pthread_mutex_t.__kind for a
// process-shared robust mutex (PTHREAD_MUTEX_ROBUST_NORMAL_NP |
// PTHREAD_MUTEX_PSHARED_BIT), which liblmdb creates in lock.mdb. Other C
// libraries (musl, as in Alpine images) lay out pthread_mutex_t differently,
// so this doubles as a check that lock.mdb was written by a glibc build.
const GlibcRobustSharedMutexKind = 0x90

// glibc keeps __kind at byte 16 of pthread_mutex_t on both amd64 and arm64
// (__lock, __count, __owner, __nusers come first).
const glibcMutexKindOffset = 16

const cacheLine = 64

// LockLayout describes where liblmdb puts things in lock.mdb. The layout
// depends on the size of pthread_mutex_t on the platform liblmdb was built
// for (MDB_txninfo embeds two of them).
type LockLayout struct {
	MutexSize int    // sizeof(pthread_mutex_t)
	Format    uint32 // expected mtb_format
	MutexKind uint32 // expected glibc __kind of both mutexes; 0 skips the check
}

// LayoutFor returns the lock layout of liblmdb on the given GOARCH, with the
// default lock format.
func LayoutFor(goarch string) (LockLayout, error) {
	switch goarch {
	case "amd64":
		return LockLayout{MutexSize: 40, Format: DefaultLockFormat, MutexKind: GlibcRobustSharedMutexKind}, nil
	case "arm64":
		return LockLayout{MutexSize: 48, Format: DefaultLockFormat, MutexKind: GlibcRobustSharedMutexKind}, nil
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

const rmutexOffset = 8

// wmutexOffset: MDB_txbody is padded to a cache line; the write mutex
// follows in its own cache line.
func (l LockLayout) wmutexOffset() int { return roundUp(l.numReadersOffset()+4, cacheLine) }

// readersOffset: the reader slots follow the write mutex's cache line.
func (l LockLayout) readersOffset() int {
	return l.wmutexOffset() + roundUp(l.MutexSize, cacheLine)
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
//
// The PID is not checked for liveness (it belongs to another PID
// namespace). A slot left behind by a process that died keeps pinning its
// snapshot until liblmdb clears it (mdb_reader_check, run by strfry), so it
// is counted like any other.
func (r Reader) Active() bool { return r.PID != 0 && r.TxnID != InvalidTxnID }

// ReaderTable is the reader table of lock.mdb.
type ReaderTable struct {
	Format     uint32
	TxnID      uint64   // last committed write transaction, as seen by the lock file
	NumReaders int      // slots ever claimed (high-water mark, mti_numreaders)
	MaxReaders int      // slots that fit in the file
	Readers    []Reader // claimed slots (PID != 0) among the first NumReaders
}

// Claimed is the number of slots currently claimed (PID != 0), whether or
// not they hold a snapshot right now.
func (t ReaderTable) Claimed() int { return len(t.Readers) }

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

// LockReadAttempts bounds how often ReadReaderTable reads lock.mdb while
// looking for a consistent table.
const LockReadAttempts = 5

// ReadReaderTableFile reads the reader table in lock.mdb (see ReadReaderTable).
func ReadReaderTableFile(path string, layout LockLayout) (ReaderTable, error) {
	f, err := os.Open(path)
	if err != nil {
		return ReaderTable{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ReaderTable{}, err
	}
	return ReadReaderTable(f, fi.Size(), layout)
}

// ReadReaderTable reads and validates the reader table from r, the content
// of lock.mdb (size bytes).
//
// The header and the slots are not read at one instant: readers and the
// writer update them while we copy. So the whole file is read, then the
// header is read again, and the table is used only if
//
//   - the magic, format and number of claimed slots did not change, and
//   - the header's transaction ID did not go backwards, and
//   - no slot holds a snapshot newer than the header read last (a reader
//     takes its snapshot from the header, so this only fails on torn or
//     misplaced data).
//
// The header read last provides TxnID, so lags are never negative. Up to
// LockReadAttempts reads are made before giving up with ErrUnstable.
func ReadReaderTable(r io.ReaderAt, size int64, layout LockLayout) (ReaderTable, error) {
	if size < 0 || size > maxLockFileSize {
		return ReaderTable{}, fmt.Errorf("lmdbfile: implausible lock file size %d", size)
	}
	buf := make([]byte, size)
	var lastErr error
	for range LockReadAttempts {
		if _, err := r.ReadAt(buf, 0); err != nil {
			return ReaderTable{}, fmt.Errorf("lmdbfile: read lock file: %w", err)
		}
		t, err := ParseReaderTable(buf, layout)
		if err != nil {
			return ReaderTable{}, err
		}
		hdr := make([]byte, layout.wmutexOffset())
		if _, err := r.ReadAt(hdr, 0); err != nil {
			return ReaderTable{}, fmt.Errorf("lmdbfile: re-read lock header: %w", err)
		}
		if lastErr = t.checkAgainstHeader(hdr, layout); lastErr == nil {
			return t, nil
		}
	}
	return ReaderTable{}, fmt.Errorf("%w: lock file: %v", ErrUnstable, lastErr)
}

// maxLockFileSize: 128 KiB fits about 2000 reader slots; strfry uses 256.
const maxLockFileSize = 1 << 20

func (t *ReaderTable) checkAgainstHeader(hdr []byte, layout LockLayout) error {
	if le.Uint32(hdr[0:4]) != Magic || le.Uint32(hdr[4:8]) != t.Format {
		return errors.New("header changed")
	}
	if n := int(le.Uint32(hdr[layout.numReadersOffset():])); n != t.NumReaders {
		return fmt.Errorf("claimed slots changed from %d to %d", t.NumReaders, n)
	}
	txn := le.Uint64(hdr[layout.txnIDOffset():])
	if txn < t.TxnID {
		return fmt.Errorf("transaction ID went back from %d to %d", t.TxnID, txn)
	}
	for _, r := range t.Readers {
		if r.Active() && r.TxnID > txn {
			return fmt.Errorf("slot %d holds snapshot %d, newer than the last transaction %d", r.Slot, r.TxnID, txn)
		}
	}
	t.TxnID = txn
	return nil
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
	if (len(buf)-base)%readerSize != 0 || t.MaxReaders < 1 {
		return ReaderTable{}, fmt.Errorf("lmdbfile: lock file size %d does not fit the layout (different liblmdb build?)", len(buf))
	}
	if err := checkABI(buf, layout); err != nil {
		return ReaderTable{}, err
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
		// Padding inside a slot is never written: data there means the
		// slots are not where this layout puts them.
		if !allZero(s[readerPIDOffset+4:readerTIDOffset]) || !allZero(s[readerTIDOffset+8:readerSize]) {
			return ReaderTable{}, fmt.Errorf("lmdbfile: reader slot %d: data in padding (different liblmdb build?)", i)
		}
		if r.PID != 0 {
			t.Readers = append(t.Readers, r)
		}
	}
	return t, nil
}

// checkABI verifies that lock.mdb was laid out by the liblmdb build this
// layout describes: glibc mutexes where expected, and untouched padding
// after the header and after the write mutex.
func checkABI(buf []byte, layout LockLayout) error {
	if layout.MutexKind != 0 {
		for _, off := range []int{rmutexOffset, layout.wmutexOffset()} {
			if k := le.Uint32(buf[off+glibcMutexKindOffset:]); k != layout.MutexKind {
				return fmt.Errorf("lmdbfile: lock file mutex at %d has kind %#x, expected %#x "+
					"(liblmdb not built against glibc, or a different layout)", off, k, layout.MutexKind)
			}
		}
	}
	if !allZero(buf[layout.numReadersOffset()+4:layout.wmutexOffset()]) ||
		!allZero(buf[layout.wmutexOffset()+layout.MutexSize:layout.readersOffset()]) {
		return errors.New("lmdbfile: lock file: data in header padding (different liblmdb build?)")
	}
	return nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

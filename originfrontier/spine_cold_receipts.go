package originfrontier

// Cold receipts are optional, derived read snapshots. The frontier database
// remains authoritative; an unavailable or stale snapshot must use that database.
import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math/bits"
	"os"
)

const coldDirectoryRecord = 65
const coldRawDirectoryEntry = 24

var coldReceiptCRC = crc32.MakeTable(crc32.Castagnoli)

// The directory itself stays on disk. Lookup needs one directory entry and one
// small bucket; it does not allocate a directory proportional to history size.
type coldDirectoryScreen struct {
	file    *os.File
	bits    uint
	data    int64
	buckets uint64
}

func newColdDirectoryScreen(file *os.File, count uint64) coldDirectoryScreen {
	width := uint(bits.Len64(max(uint64(1), count/128)))
	width = min(width, 24)
	return coldDirectoryScreen{file: file, bits: width, buckets: uint64(1) << width, data: int64(uint64(1)<<width) * coldRawDirectoryEntry}
}

func (s coldDirectoryScreen) bucket(key []byte) uint64 {
	return uint64(binary.BigEndian.Uint32(key[:4]) >> (32 - s.bits))
}

func (s coldDirectoryScreen) find(key []byte, scratch []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("cold directory requires a full key")
	}
	bucket := s.bucket(key)
	var entry [coldRawDirectoryEntry]byte
	if _, err := s.file.ReadAt(entry[:], int64(bucket)*coldRawDirectoryEntry); err != nil {
		return nil, err
	}
	if coldRawEntryCRC(entry[:], bucket) != binary.BigEndian.Uint32(entry[20:24]) {
		return nil, errors.New("invalid cold directory checksum")
	}
	start, end := binary.BigEndian.Uint64(entry[:8]), binary.BigEndian.Uint64(entry[8:16])
	if end < start || (end-start)%coldDirectoryRecord != 0 {
		return nil, errors.New("invalid cold directory range")
	}
	if end-start > uint64(len(scratch)) {
		return nil, errors.New("cold directory bucket exceeds screen bound")
	}
	raw := scratch[:int(end-start)]
	if len(raw) == 0 {
		return nil, nil
	}
	if _, err := s.file.ReadAt(raw, s.data+int64(start)); err != nil {
		return nil, err
	}
	if crc32.Checksum(raw, coldReceiptCRC) != binary.BigEndian.Uint32(entry[16:20]) {
		return nil, errors.New("invalid cold bucket checksum")
	}
	lo, hi := 0, len(raw)/coldDirectoryRecord
	for lo < hi {
		mid := (lo + hi) / 2
		if bytes.Compare(raw[mid*coldDirectoryRecord:mid*coldDirectoryRecord+32], key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == len(raw)/coldDirectoryRecord || !bytes.Equal(raw[lo*coldDirectoryRecord:lo*coldDirectoryRecord+32], key) {
		return nil, nil
	}
	state := raw[lo*coldDirectoryRecord+32]
	if state > 7 {
		return nil, errors.New("invalid cold directory response flag")
	}
	return raw[lo*coldDirectoryRecord : (lo+1)*coldDirectoryRecord], nil
}

func (s coldDirectoryScreen) lookup(key []byte, scratch []byte) (bool, bool, error) {
	raw, err := s.find(key, scratch)
	return raw != nil, raw != nil && raw[32]&1 != 0, err
}

func (s coldDirectoryScreen) receipt(key []byte, host, uri string, scratch []byte) (nativeURLReceipt, bool, error) {
	raw, err := s.find(key, scratch)
	if err != nil || raw == nil {
		return nativeURLReceipt{}, false, err
	}
	if binary.BigEndian.Uint64(raw[57:65]) != URLFingerprint(host) {
		return nativeURLReceipt{}, false, errors.New("cold receipt host identity mismatch")
	}
	if raw[32]&2 == 0 {
		uri = ""
	} else if uri == "" || !bytes.Equal(nativeURLKey(uri)[1:], key) {
		return nativeURLReceipt{}, false, errors.New("cold receipt URL identity mismatch")
	}
	return nativeURLReceipt{ID: binary.BigEndian.Uint64(raw[33:41]), KnownAt: binary.BigEndian.Uint64(raw[41:49]), VisitedAt: binary.BigEndian.Uint64(raw[49:57]), Host: host, URI: uri, Responded: raw[32]&1 != 0, TerminalSeen: raw[32]&4 != 0}, true, nil
}

// A streaming builder writes the directory and data independently. Its memory
// remains two fixed buffers, not an in-memory map of the entire history.
type coldDirectoryWriter struct {
	screen          coldDirectoryScreen
	directory, data *bufio.Writer
	bucket          uint64
	start, end      uint64
	previous        [32]byte
	count           uint64
	bucketCRC       uint32
}

func coldRawEntryCRC(entry []byte, bucket uint64) uint32 {
	var identity [8]byte
	binary.BigEndian.PutUint64(identity[:], bucket)
	return crc32.Update(crc32.Checksum(entry[:20], coldReceiptCRC), coldReceiptCRC, identity[:])
}

func newColdDirectoryWriter(s coldDirectoryScreen) *coldDirectoryWriter {
	return &coldDirectoryWriter{screen: s, directory: bufio.NewWriterSize(io.NewOffsetWriter(s.file, 0), 64<<10), data: bufio.NewWriterSize(io.NewOffsetWriter(s.file, s.data), 1<<20)}
}

func (w *coldDirectoryWriter) closeBucket() error {
	var entry [coldRawDirectoryEntry]byte
	binary.BigEndian.PutUint64(entry[:8], w.start)
	binary.BigEndian.PutUint64(entry[8:16], w.end)
	binary.BigEndian.PutUint32(entry[16:20], w.bucketCRC)
	binary.BigEndian.PutUint32(entry[20:24], coldRawEntryCRC(entry[:], w.bucket))
	if _, err := w.directory.Write(entry[:]); err != nil {
		return err
	}
	w.bucket++
	w.start = w.end
	w.bucketCRC = 0
	return nil
}

func (w *coldDirectoryWriter) add(key []byte, responded bool) error {
	return w.addReceipt(key, nativeURLReceipt{Responded: responded})
}

func (w *coldDirectoryWriter) addReceipt(key []byte, receipt nativeURLReceipt) error {
	if len(key) != 32 || w.count > 0 && bytes.Compare(w.previous[:], key) >= 0 {
		return errors.New("cold directory requires unique sorted full keys")
	}
	for w.bucket < w.screen.bucket(key) {
		if err := w.closeBucket(); err != nil {
			return err
		}
	}
	var row [coldDirectoryRecord]byte
	copy(row[:], key)
	if receipt.Responded {
		row[32] = 1
	}
	if receipt.TerminalSeen {
		row[32] |= 4
	}
	if receipt.URI != "" {
		row[32] |= 2
	}
	binary.BigEndian.PutUint64(row[33:41], receipt.ID)
	binary.BigEndian.PutUint64(row[41:49], receipt.KnownAt)
	binary.BigEndian.PutUint64(row[49:57], receipt.VisitedAt)
	binary.BigEndian.PutUint64(row[57:65], URLFingerprint(receipt.Host))
	if _, err := w.data.Write(row[:]); err != nil {
		return err
	}
	w.bucketCRC = crc32.Update(w.bucketCRC, coldReceiptCRC, row[:])
	copy(w.previous[:], key)
	w.end += coldDirectoryRecord
	w.count++
	return nil
}

func (w *coldDirectoryWriter) finish() error {
	for w.bucket < w.screen.buckets {
		if err := w.closeBucket(); err != nil {
			return err
		}
	}
	if err := w.directory.Flush(); err != nil {
		return err
	}
	if err := w.data.Flush(); err != nil {
		return err
	}
	return w.screen.file.Sync()
}

func (w *coldDirectoryWriter) stats() (uint64, uint64) { return w.count, w.end }

package originfrontier

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/bits"
	"os"
	"sort"
	"testing"
)

// A second read-only algorithm screen: one aligned, checksummed page rather
// than a whole unaligned bucket. Hash interpolation chooses the first page;
// exact range comparisons and bounded binary search establish the answer.
const coldPageSize = 4096
const coldPageHeader = 48
const coldPageDirectory = 24
const coldPageRows = (coldPageSize - coldPageHeader - 4) / coldDirectoryRecord

var coldPageMagic = [8]byte{'D', 'L', 'C', 'P', 'A', 'G', 'E', 1}
var coldPageCRC = crc32.MakeTable(crc32.Castagnoli)
var errColdPageUnavailable = errors.New("cold page unavailable; use authoritative lookup")

type coldPagedScreen struct {
	file    *os.File
	bits    uint
	data    int64
	buckets uint64
}

func newColdPagedScreen(f *os.File, n uint64) coldPagedScreen {
	width := min(uint(bits.Len64(max(uint64(1), n/1024))), 24)
	buckets := uint64(1) << width
	return coldPagedScreen{file: f, bits: width, buckets: buckets, data: int64((buckets*coldPageDirectory + coldPageSize - 1) &^ (coldPageSize - 1))}
}

func (s coldPagedScreen) bucket(key []byte) uint64 {
	return uint64(binary.BigEndian.Uint32(key[:4]) >> (32 - s.bits))
}

func (s coldPagedScreen) readPage(bucket uint64, start int64, page, pages int, scratch []byte) ([]byte, uint64, error) {
	if len(scratch) < coldPageSize || start%int64(coldPageSize) != 0 || page < 0 || page >= pages {
		return nil, 0, errColdPageUnavailable
	}
	raw := scratch[:coldPageSize]
	if _, err := s.file.ReadAt(raw, start+int64(page*coldPageSize)); err != nil {
		return nil, 0, err
	}
	if !bytes.Equal(raw[:8], coldPageMagic[:]) || binary.BigEndian.Uint64(raw[8:16]) != bucket || binary.BigEndian.Uint32(raw[16:20]) != uint32(page) || binary.BigEndian.Uint32(raw[20:24]) != uint32(boolCold(page+1 == pages)) || crc32.Checksum(raw[:coldPageSize-4], coldPageCRC) != binary.BigEndian.Uint32(raw[coldPageSize-4:]) {
		return nil, 0, errColdPageUnavailable
	}
	live := binary.BigEndian.Uint64(raw[24:32])
	if live == 0 || live>>coldPageRows != 0 {
		return nil, 0, errColdPageUnavailable
	}
	return raw, live, nil
}

func boolCold(v bool) int {
	if v {
		return 1
	}
	return 0
}

func coldDirectoryEntryCRC(entry []byte, bucket uint64) uint32 {
	var identity [8]byte
	binary.BigEndian.PutUint64(identity[:], bucket)
	return crc32.Update(crc32.Checksum(entry[:16], coldPageCRC), coldPageCRC, identity[:])
}

func (s coldPagedScreen) find(key []byte, scratch []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errColdPageUnavailable
	}
	bucket := s.bucket(key)
	var entry [coldPageDirectory]byte
	if _, err := s.file.ReadAt(entry[:], int64(bucket)*coldPageDirectory); err != nil {
		return nil, err
	}
	if coldDirectoryEntryCRC(entry[:], bucket) != binary.BigEndian.Uint32(entry[16:20]) {
		return nil, errColdPageUnavailable
	}
	start, count := binary.BigEndian.Uint64(entry[:8]), binary.BigEndian.Uint64(entry[8:16])
	if count == 0 {
		return nil, nil
	}
	pages := int((count + coldPageRows - 1) / coldPageRows)
	if count > coldPageRows*64 || start > uint64(^uint64(0)>>1) || start%4096 != 0 {
		return nil, errColdPageUnavailable
	}
	position, _ := bits.Mul64(binary.BigEndian.Uint64(key[:8])<<s.bits, count)
	page := int(position / coldPageRows)
	lo, hi := 0, pages-1
	for attempt := 0; attempt < 8 && lo <= hi; attempt++ {
		raw, live, err := s.readPage(bucket, s.data+int64(start), page, pages, scratch)
		if err != nil {
			return nil, err
		}
		first, last := bits.TrailingZeros64(live), 63-bits.LeadingZeros64(live)
		keyAt := func(index int) []byte { at := coldPageHeader + index*coldDirectoryRecord; return raw[at : at+32] }
		if bytes.Compare(key, keyAt(first)) < 0 {
			hi = page - 1
			if attempt == 0 {
				page--
			} else {
				page = (lo + hi) / 2
			}
			continue
		}
		if bytes.Compare(key, keyAt(last)) > 0 {
			lo = page + 1
			if attempt == 0 {
				page++
			} else {
				page = (lo + hi) / 2
			}
			continue
		}
		if live&(live+1) == 0 {
			left, right := 0, last+1
			for left < right {
				mid := (left + right) / 2
				if bytes.Compare(keyAt(mid), key) < 0 {
					left = mid + 1
				} else {
					right = mid
				}
			}
			if left <= last && bytes.Equal(keyAt(left), key) {
				at := coldPageHeader + left*coldDirectoryRecord
				return raw[at : at+coldDirectoryRecord], nil
			}
		} else {
			for remaining := live; remaining != 0; remaining &= remaining - 1 {
				i := bits.TrailingZeros64(remaining)
				if bytes.Equal(keyAt(i), key) {
					at := coldPageHeader + i*coldDirectoryRecord
					return raw[at : at+coldDirectoryRecord], nil
				}
			}
		}
		return nil, nil
	}
	if lo > hi {
		return nil, nil
	}
	return nil, errColdPageUnavailable
}

func decodeColdReceipt(raw, key []byte, host, uri string) (nativeURLReceipt, bool, error) {
	if raw == nil {
		return nativeURLReceipt{}, false, nil
	}
	if len(raw) != coldDirectoryRecord || raw[32] > 7 || binary.BigEndian.Uint64(raw[57:65]) != URLFingerprint(host) {
		return nativeURLReceipt{}, false, errColdPageUnavailable
	}
	if raw[32]&2 == 0 {
		uri = ""
	} else if uri == "" || !bytes.Equal(nativeURLKey(uri)[1:], key) {
		return nativeURLReceipt{}, false, errColdPageUnavailable
	}
	return nativeURLReceipt{ID: binary.BigEndian.Uint64(raw[33:41]), KnownAt: binary.BigEndian.Uint64(raw[41:49]), VisitedAt: binary.BigEndian.Uint64(raw[49:57]), Host: host, URI: uri, Responded: raw[32]&1 != 0, TerminalSeen: raw[32]&4 != 0}, true, nil
}

func (s coldPagedScreen) receipt(key []byte, host, uri string, scratch []byte) (nativeURLReceipt, bool, error) {
	raw, err := s.find(key, scratch)
	if err != nil {
		return nativeURLReceipt{}, false, err
	}
	return decodeColdReceipt(raw, key, host, uri)
}

type coldPagedWriter struct {
	screen                                       coldPagedScreen
	directory, data                              *bufio.Writer
	bucket, count, bucketCount, bucketStart, end uint64
	page                                         int
	used                                         int
	buffer                                       [coldPageSize]byte
	previous                                     [32]byte
}

func newColdPagedWriter(s coldPagedScreen) *coldPagedWriter {
	return &coldPagedWriter{screen: s, directory: bufio.NewWriterSize(io.NewOffsetWriter(s.file, 0), 64<<10), data: bufio.NewWriterSize(io.NewOffsetWriter(s.file, s.data), 1<<20)}
}

func (w *coldPagedWriter) flushPage(last bool) error {
	if w.used == 0 {
		return nil
	}
	copy(w.buffer[:8], coldPageMagic[:])
	binary.BigEndian.PutUint64(w.buffer[8:16], w.bucket)
	binary.BigEndian.PutUint32(w.buffer[16:20], uint32(w.page))
	binary.BigEndian.PutUint32(w.buffer[20:24], uint32(boolCold(last)))
	binary.BigEndian.PutUint64(w.buffer[24:32], (uint64(1)<<w.used)-1)
	binary.BigEndian.PutUint32(w.buffer[coldPageSize-4:], crc32.Checksum(w.buffer[:coldPageSize-4], coldPageCRC))
	if _, err := w.data.Write(w.buffer[:]); err != nil {
		return err
	}
	w.end += coldPageSize
	w.page++
	w.used = 0
	clear(w.buffer[:])
	return nil
}

func (w *coldPagedWriter) closeBucket() error {
	if err := w.flushPage(true); err != nil {
		return err
	}
	var entry [coldPageDirectory]byte
	binary.BigEndian.PutUint64(entry[:8], w.bucketStart)
	binary.BigEndian.PutUint64(entry[8:16], w.bucketCount)
	binary.BigEndian.PutUint32(entry[16:20], coldDirectoryEntryCRC(entry[:], w.bucket))
	if _, err := w.directory.Write(entry[:]); err != nil {
		return err
	}
	w.bucket++
	w.bucketCount = 0
	w.bucketStart = w.end
	w.page = 0
	return nil
}

func (w *coldPagedWriter) addReceipt(key []byte, r nativeURLReceipt) error {
	if len(key) != 32 || w.count > 0 && bytes.Compare(w.previous[:], key) >= 0 {
		return errors.New("paged cold keys must be unique and sorted")
	}
	for w.bucket < w.screen.bucket(key) {
		if err := w.closeBucket(); err != nil {
			return err
		}
	}
	if w.used == coldPageRows {
		if err := w.flushPage(false); err != nil {
			return err
		}
	}
	row := w.buffer[coldPageHeader+w.used*coldDirectoryRecord : coldPageHeader+(w.used+1)*coldDirectoryRecord]
	copy(row[:32], key)
	if r.Responded {
		row[32] = 1
	}
	if r.TerminalSeen {
		row[32] |= 4
	}
	if r.URI != "" {
		row[32] |= 2
	}
	binary.BigEndian.PutUint64(row[33:41], r.ID)
	binary.BigEndian.PutUint64(row[41:49], r.KnownAt)
	binary.BigEndian.PutUint64(row[49:57], r.VisitedAt)
	binary.BigEndian.PutUint64(row[57:65], URLFingerprint(r.Host))
	w.used++
	w.count++
	w.bucketCount++
	copy(w.previous[:], key)
	return nil
}

func (w *coldPagedWriter) finish() error {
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

func (w *coldPagedWriter) stats() (uint64, uint64) { return w.count, w.end }

func TestColdPagedReceiptsMatchUniformAndNonuniformKeys(t *testing.T) {
	for _, concentrated := range []bool{false, true} {
		t.Run(fmt.Sprintf("concentrated=%v", concentrated), func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "paged-*")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			count := uint64(10000)
			if concentrated {
				count = 1000000
			}
			s := newColdPagedScreen(f, count)
			w := newColdPagedWriter(s)
			type probe struct {
				key [32]byte
				row nativeURLReceipt
			}
			var probes []probe
			for i := 0; i < 2000; i++ {
				uri := fmt.Sprintf("https://fixture.test/page/%d", i)
				key := sha256.Sum256([]byte(uri))
				row := nativeURLReceipt{ID: uint64(i + 1), Host: "fixture.test", URI: uri, Responded: i%3 == 0, KnownAt: uint64(i + 3), VisitedAt: uint64(i + 4)}
				if concentrated {
					clear(key[:3])
					row.URI = ""
				}
				probes = append(probes, probe{key, row})
			}
			sort.Slice(probes, func(i, j int) bool { return bytes.Compare(probes[i].key[:], probes[j].key[:]) < 0 })
			for _, p := range probes {
				if err := w.addReceipt(p.key[:], p.row); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.finish(); err != nil {
				t.Fatal(err)
			}
			scratch := make([]byte, coldPageSize)
			for _, p := range probes {
				got, found, err := s.receipt(p.key[:], p.row.Host, p.row.URI, scratch)
				if err != nil || !found || got != p.row {
					t.Fatal("paged receipt changed", p.row.ID, found, err)
				}
				missing := sha256.Sum256(append([]byte("synthetic-missing/"), p.key[:]...))
				if found, err := s.find(missing[:], scratch); err != nil || found != nil {
					t.Fatal("missing key changed", err)
				}
			}
		})
	}
}

func TestColdPagedCorruptionCannotBecomeMissingOrDifferentMetadata(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "paged-corrupt-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := newColdPagedScreen(f, 1)
	w := newColdPagedWriter(s)
	uri := "https://fixture.test/page"
	key := sha256.Sum256([]byte(uri))
	row := nativeURLReceipt{ID: 19, URI: uri, Host: "fixture.test", Responded: true}
	if err := w.addReceipt(key[:], row); err != nil {
		t.Fatal(err)
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	scratch := make([]byte, coldPageSize)
	if _, found, err := s.receipt(key[:], row.Host, uri, scratch); err != nil || !found {
		t.Fatal(found, err)
	}
	var entry [coldPageDirectory]byte
	offset := int64(s.bucket(key[:])) * coldPageDirectory
	if _, err := f.ReadAt(entry[:], offset); err != nil {
		t.Fatal(err)
	}
	pageOffset := s.data + int64(binary.BigEndian.Uint64(entry[:8]))
	var saved [1]byte
	if _, err := f.ReadAt(saved[:], pageOffset+coldPageHeader+33); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{saved[0] ^ 1}, pageOffset+coldPageHeader+33); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.receipt(key[:], row.Host, uri, scratch); !errors.Is(err, errColdPageUnavailable) {
		t.Fatal("corrupt receipt trusted", err)
	}
	if _, err := f.WriteAt(saved[:], pageOffset+coldPageHeader+33); err != nil {
		t.Fatal(err)
	}
	// A damaged directory count must not turn an existing bucket into empty.
	entry[15] ^= 1
	if _, err := f.WriteAt(entry[:], offset); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.receipt(key[:], row.Host, uri, scratch); !errors.Is(err, errColdPageUnavailable) {
		t.Fatal("corrupt directory trusted", err)
	}
}

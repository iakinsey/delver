package originfrontier

// Sequential persistence for the independent owner. The I/O goroutine owns the
// file; it never accesses scheduling state. This is not a synchronous database
// transaction adapter. Loss bounds are enforced by the owner before enqueueing.
import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"time"
)

const journalMagic = "DLVRFN01"
const maximumFrame = 16 << 20

var checksumTable = crc32.MakeTable(crc32.Castagnoli)

type journalEvent struct {
	Consume  []uint64 `json:",omitempty"`
	Sequence uint64
	Offer    *Work        `json:",omitempty"`
	Remove   []uint64     `json:",omitempty"`
	Reward   *rewardEvent `json:",omitempty"`
}
type rewardEvent struct {
	Site   string
	Useful bool
}
type journalWrite struct {
	sequence uint64
	frame    []byte
}
type diskJournal struct {
	input   chan journalWrite
	stop    chan struct{}
	done    chan struct{}
	synced  chan uint64
	failure error
}
type JournalOptions struct {
	SyncInterval                      time.Duration
	MaxVolatileWork, MaxVolatileBytes int
}

func defaultJournalOptions(o JournalOptions) (JournalOptions, error) {
	if o.SyncInterval == 0 {
		o.SyncInterval = 100 * time.Millisecond
	}
	if o.MaxVolatileWork == 0 {
		o.MaxVolatileWork = 256
	}
	if o.MaxVolatileBytes == 0 {
		o.MaxVolatileBytes = 8 << 20
	}
	if o.SyncInterval < time.Millisecond || o.MaxVolatileWork < 128 || o.MaxVolatileBytes < 4096 {
		return o, errors.New("invalid journal bounds")
	}
	return o, nil
}
func encodeEvent(e journalEvent) ([]byte, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if len(raw) > maximumFrame {
		return nil, errors.New("frontier journal frame too large")
	}
	frame := make([]byte, 8+len(raw))
	binary.LittleEndian.PutUint32(frame, uint32(len(raw)))
	binary.LittleEndian.PutUint32(frame[4:], crc32.Checksum(raw, checksumTable))
	copy(frame[8:], raw)
	return frame, nil
}
func openJournal(path string, o JournalOptions, visit func(journalEvent) error) (*diskJournal, uint64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, 0, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	stat, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if stat.Size() == 0 {
		if _, err = f.WriteString(journalMagic); err != nil {
			return nil, 0, err
		}
		if err = f.Sync(); err != nil {
			return nil, 0, err
		}
		directory, openErr := os.Open(filepath.Dir(path))
		if openErr != nil {
			return nil, 0, openErr
		}
		syncErr := directory.Sync()
		closeErr := directory.Close()
		if syncErr != nil {
			return nil, 0, syncErr
		}
		if closeErr != nil {
			return nil, 0, closeErr
		}
		if _, err = f.Seek(0, 0); err != nil {
			return nil, 0, err
		}
	}
	magic := make([]byte, len(journalMagic))
	if _, err = io.ReadFull(f, magic); err != nil {
		return nil, 0, err
	}
	if string(magic) != journalMagic {
		return nil, 0, errors.New("unsupported frontier journal")
	}
	offset := int64(len(journalMagic))
	sequence := uint64(0)
	for {
		header := make([]byte, 8)
		_, err = io.ReadFull(f, header)
		if err == io.EOF {
			break
		}
		if err == io.ErrUnexpectedEOF {
			if err = f.Truncate(offset); err != nil {
				return nil, 0, err
			}
			break
		}
		if err != nil {
			return nil, 0, err
		}
		n := binary.LittleEndian.Uint32(header)
		if n == 0 || n > maximumFrame {
			return nil, 0, errors.New("invalid frontier journal length")
		}
		raw := make([]byte, int(n))
		_, err = io.ReadFull(f, raw)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if err = f.Truncate(offset); err != nil {
				return nil, 0, err
			}
			break
		}
		if err != nil {
			return nil, 0, err
		}
		if crc32.Checksum(raw, checksumTable) != binary.LittleEndian.Uint32(header[4:]) {
			return nil, 0, errors.New("frontier journal checksum mismatch")
		}
		var event journalEvent
		if err = json.Unmarshal(raw, &event); err != nil {
			return nil, 0, err
		}
		if event.Sequence != sequence+1 {
			return nil, 0, errors.New("frontier journal sequence gap")
		}
		if err = visit(event); err != nil {
			return nil, 0, fmt.Errorf("replay event %d: %w", event.Sequence, err)
		}
		sequence = event.Sequence
		offset += int64(8 + n)
	}
	if _, err = f.Seek(offset, 0); err != nil {
		return nil, 0, err
	}
	if err = f.Sync(); err != nil {
		return nil, 0, err
	}
	j := &diskJournal{input: make(chan journalWrite, o.MaxVolatileWork), stop: make(chan struct{}), done: make(chan struct{}), synced: make(chan uint64, 1)}
	ok = true
	go j.run(f, o.SyncInterval, sequence)
	return j, sequence, nil
}

type syncFile interface {
	io.WriteCloser
	Sync() error
}

func (j *diskJournal) run(f syncFile, interval time.Duration, sequence uint64) {
	defer close(j.done)
	defer f.Close()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	buffer := bufio.NewWriterSize(f, 64<<10)
	dirty := false
	flush := func() error {
		if !dirty {
			return nil
		}
		if err := buffer.Flush(); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		dirty = false
		select {
		case j.synced <- sequence:
		default:
			select {
			case <-j.synced:
			default:
			}
			j.synced <- sequence
		}
		return nil
	}
	for {
		select {
		case write := <-j.input:
			if write.sequence != sequence+1 {
				j.failure = errors.New("journal submission sequence gap")
				return
			}
			if _, err := buffer.Write(write.frame); err != nil {
				j.failure = err
				return
			}
			sequence = write.sequence
			dirty = true
		case <-ticker.C:
			if err := flush(); err != nil {
				j.failure = err
				return
			}
		case <-j.stop:
			// The owner stops submitting before sending stop; drain accepted writes.
			for len(j.input) > 0 {
				write := <-j.input
				if write.sequence != sequence+1 {
					j.failure = errors.New("journal close sequence gap")
					return
				}
				if _, err := buffer.Write(write.frame); err != nil {
					j.failure = err
					return
				}
				sequence = write.sequence
				dirty = true
			}
			j.failure = flush()
			return
		}
	}
}

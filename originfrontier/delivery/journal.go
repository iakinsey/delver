package delivery

// Sequential persistence screen: SQLite is only a private RAM index here, not
// the durable store. One CRC frame records each group and is fsynced before any
// caller is acknowledged. No lease changes are persisted. Snapshot/segment
// reclamation is unfinished; this experiment cannot be deployed to production.
import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
)

type journalEvent struct {
	Kind             string
	Namespace, ID    string
	Priority, Status int
	Payload, Outputs []byte
	Updated          int64
	Enqueued         int64
}
type appendJournal struct {
	file         *os.File
	failure      error
	syncs, bytes atomic.Int64
}

const journalMagic = "DELQLOG2"
const maxJournalFrame = 256 << 20

func OpenLog(path string) (*Hub, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		f.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(deliverySchema); err != nil {
		db.Close()
		f.Close()
		return nil, err
	}
	journal := &appendJournal{file: f}
	if err = journal.replay(db); err != nil {
		db.Close()
		f.Close()
		return nil, err
	}
	h := &Hub{in: make(chan command, 128), done: make(chan struct{}), leases: map[leaseKey]string{}, queues: map[string]*Queue{}, journal: journal}
	go h.run(db)
	return h, nil
}
func (h *Hub) record(e journalEvent) {
	if h.journal != nil {
		h.events = append(h.events, e)
	}
}
func (j *appendJournal) replay(db *sql.DB) error {
	info, err := j.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		if _, err = j.file.WriteString(journalMagic); err != nil {
			return err
		}
		if err = j.file.Sync(); err != nil {
			return err
		}
		dir, err := os.Open(filepath.Dir(j.file.Name()))
		if err != nil {
			return err
		}
		defer dir.Close()
		return dir.Sync()
	}
	var magic [8]byte
	if _, err = io.ReadFull(j.file, magic[:]); err != nil {
		return err
	}
	if string(magic[:]) != journalMagic {
		return errors.New("unsupported delivery log format")
	}
	offset := int64(len(journalMagic))
	for {
		var header [8]byte
		_, err = io.ReadFull(j.file, header[:])
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			if err = j.file.Truncate(offset); err != nil {
				return err
			}
			break
		}
		if err != nil {
			return err
		}
		size := binary.LittleEndian.Uint32(header[:4])
		if size == 0 || size > maxJournalFrame {
			return errors.New("invalid delivery frame size")
		}
		data := make([]byte, int(size))
		_, err = io.ReadFull(j.file, data)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			if err = j.file.Truncate(offset); err != nil {
				return err
			}
			break
		}
		if err != nil {
			return err
		}
		if crc32.ChecksumIEEE(data) != binary.LittleEndian.Uint32(header[4:]) {
			return errors.New("delivery log checksum mismatch")
		}
		var events []journalEvent
		if err = gob.NewDecoder(bytes.NewReader(data)).Decode(&events); err != nil {
			return err
		}
		if len(events) > 16384 {
			return errors.New("oversized delivery event group")
		}
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		for _, e := range events {
			if err = applyJournal(tx, e); err != nil {
				tx.Rollback()
				return err
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		offset += 8 + int64(size)
	}
	if _, err = j.file.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	return j.file.Sync()
}
func applyJournal(tx *sql.Tx, e journalEvent) error {
	if _, err := tx.Exec("INSERT OR IGNORE INTO queue_counts(namespace) VALUES(?)", e.Namespace); err != nil {
		return err
	}
	var err error
	switch e.Kind {
	case "put":
		_, err = tx.Exec("INSERT INTO messages(namespace,id,priority,payload,updated,enqueued) VALUES(?,?,?,?,?,?)", e.Namespace, e.ID, e.Priority, e.Payload, e.Updated, e.Enqueued)
	case "save":
		_, err = tx.Exec("UPDATE messages SET outputs=?,updated=? WHERE namespace=? AND id=?", e.Outputs, e.Updated, e.Namespace, e.ID)
	case "end":
		_, err = tx.Exec("UPDATE messages SET status=?,payload=?,outputs=?,updated=?,enqueued=? WHERE namespace=? AND id=?", e.Status, e.Payload, e.Outputs, e.Updated, e.Enqueued, e.Namespace, e.ID)
	default:
		return fmt.Errorf("unsupported delivery log event %q", e.Kind)
	}
	return err
}
func (j *appendJournal) append(events []journalEvent) error {
	if j.failure != nil {
		return j.failure
	}
	if len(events) == 0 {
		return nil
	}
	var encoded bytes.Buffer
	if err := gob.NewEncoder(&encoded).Encode(events); err != nil {
		return err
	}
	if encoded.Len() > maxJournalFrame {
		return errors.New("delivery frame exceeds diagnostic size bound")
	}
	offset, err := j.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	var frame bytes.Buffer
	var header [8]byte
	binary.LittleEndian.PutUint32(header[:4], uint32(encoded.Len()))
	binary.LittleEndian.PutUint32(header[4:], crc32.ChecksumIEEE(encoded.Bytes()))
	frame.Write(header[:])
	frame.Write(encoded.Bytes())
	data := frame.Bytes()
	n, err := j.file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = j.file.Sync()
	}
	if err != nil {
		j.failure = err
		_ = j.file.Truncate(offset)
		return err
	}
	j.syncs.Add(1)
	j.bytes.Add(int64(len(data)))
	return nil
}

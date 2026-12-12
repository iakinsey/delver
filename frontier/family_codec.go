package frontier

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"github.com/golang/snappy"
	"hash/crc32"
	"io"
	"strings"
	"sync"
)

var familyMagic = []byte{0xd7, 'D', 'F', 1}

const maxFamilyDecoded = 128 << 20

var familyBuffers = sync.Pool{New: func() interface{} { return []byte(nil) }}

// Small and incompressible evidence keeps its legacy JSON representation.
// Snappy is bounded and optimized for frequent mutable evidence writes.
func encodeFamily(raw []byte) ([]byte, error) {
	if len(raw) < 4096 || len(raw) > maxFamilyDecoded {
		return raw, nil
	}
	buffer := familyBuffers.Get().([]byte)
	encoded := snappy.Encode(buffer, raw)
	defer func() {
		if cap(encoded) <= 1<<20 {
			clear(encoded[:cap(encoded)])
			familyBuffers.Put(encoded[:cap(encoded)])
		}
	}()
	if (len(encoded)+12)*100 > len(raw)*85 {
		return raw, nil
	}
	out := make([]byte, 12+len(encoded))
	copy(out, []byte{0xd7, 'D', 'F', 2})
	binary.BigEndian.PutUint32(out[4:8], uint32(len(raw)))
	binary.BigEndian.PutUint32(out[8:12], crc32.ChecksumIEEE(raw))
	copy(out[12:], encoded)
	return out, nil
}
func decodeFamily(raw []byte) ([]byte, error) {
	if len(raw) == 0 || raw[0] != familyMagic[0] {
		return raw, nil
	}
	if len(raw) >= 12 && bytes.Equal(raw[:4], []byte{0xd7, 'D', 'F', 2}) {
		n, e := snappy.DecodedLen(raw[12:])
		if e != nil {
			return nil, e
		}
		if n > maxFamilyDecoded || n != int(binary.BigEndian.Uint32(raw[4:8])) {
			return nil, fmt.Errorf("invalid family evidence expansion")
		}
		out, e := snappy.Decode(nil, raw[12:])
		if e != nil {
			return nil, e
		}
		if crc32.ChecksumIEEE(out) != binary.BigEndian.Uint32(raw[8:12]) {
			return nil, fmt.Errorf("family evidence checksum mismatch")
		}
		return out, nil
	}
	if len(raw) < 8 || !bytes.Equal(raw[:4], familyMagic) {
		return nil, fmt.Errorf("unsupported family evidence encoding")
	}
	size := int64(binary.BigEndian.Uint32(raw[4:8]))
	if size > maxFamilyDecoded {
		return nil, fmt.Errorf("family evidence expansion exceeds bound")
	}
	r, e := zlib.NewReader(bytes.NewReader(raw[8:]))
	if e != nil {
		return nil, e
	}
	defer r.Close()
	out, e := io.ReadAll(io.LimitReader(r, size+1))
	if e != nil {
		return nil, e
	}
	if int64(len(out)) != size {
		return nil, fmt.Errorf("family evidence length mismatch")
	}
	return out, nil
}
func decodeStored(key string, raw []byte) ([]byte, error) {
	if compactTrapEncoding(raw) {
		if !strings.HasPrefix(key, "trap/family/") {
			return nil, fmt.Errorf("compact trap encoding at unsupported destination")
		}
		f, err := decodeCompactTrapFamily(raw)
		if err != nil {
			return nil, err
		}
		return json.Marshal(f)
	}
	if familyKey(key) {
		return decodeFamily(raw)
	}
	return raw, nil
}
func encodeStored(key string, raw []byte) ([]byte, error) {
	if familyKey(key) {
		return encodeFamily(raw)
	}
	return raw, nil
}

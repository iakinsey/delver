package repetition

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/trap"
	"strings"
)

// DestinationVector retains the configured destination set, independently of
// the much smaller structural/text sketch limits. The wire format remains
// compatible with older profiles and preserves uint64 bits through JSON relays.
type DestinationVector []uint64

const maximumDestinations = 4096

func (v DestinationVector) MarshalJSON() ([]byte, error) {
	if len(v) == 0 {
		return []byte("null"), nil
	}
	if len(v) > maximumDestinations {
		return nil, fmt.Errorf("destination vector exceeds %d hashes", maximumDestinations)
	}
	raw := make([]byte, len(v)*8)
	for i, n := range v {
		binary.LittleEndian.PutUint64(raw[i*8:], n)
	}
	return json.Marshal("v1:" + base64.StdEncoding.EncodeToString(raw))
}
func (v *DestinationVector) UnmarshalJSON(raw []byte) error {
	if len(raw) > 128*1024 {
		return fmt.Errorf("destination vector exceeds wire limit")
	}
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		*v = nil
		return nil
	}
	if len(raw) > 0 && raw[0] == '[' {
		var legacy []uint64
		if err := json.Unmarshal(raw, &legacy); err != nil {
			return err
		}
		if len(legacy) > maximumDestinations {
			return fmt.Errorf("destination vector exceeds %d hashes", maximumDestinations)
		}
		*v = legacy
		return nil
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return err
	}
	if !strings.HasPrefix(encoded, "v1:") {
		return fmt.Errorf("unsupported destination vector encoding")
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, "v1:"))
	if err != nil {
		return err
	}
	if len(data) > maximumDestinations*8 || len(data)%8 != 0 {
		return fmt.Errorf("invalid destination vector length")
	}
	result := make(DestinationVector, len(data)/8)
	for i := range result {
		result[i] = binary.LittleEndian.Uint64(data[i*8:])
	}
	*v = result
	return nil
}

// Wide destination sets use an additive field. The legacy field remains a
// valid bounded sketch (or null), so rollback readers can open the database.
// New readers also accept the original direct encoding.
func (p Profile) MarshalJSON() ([]byte, error) {
	type alias Profile
	wire := struct {
		*alias
		Legacy interface{}       `json:"destinations"`
		Full   DestinationVector `json:"destination_set,omitempty"`
	}{alias: (*alias)(&p)}
	if len(p.Destinations) <= 128 {
		wire.Legacy = trap.HashVector(p.Destinations)
	} else {
		wire.Full = p.Destinations
	}
	return json.Marshal(wire)
}
func (p *Profile) UnmarshalJSON(raw []byte) error {
	type alias Profile
	var value Profile
	wire := struct {
		*alias
		Destinations DestinationVector `json:"destinations"`
		Full         DestinationVector `json:"destination_set"`
	}{alias: (*alias)(&value)}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	value.Destinations = wire.Destinations
	if len(wire.Full) > 0 {
		value.Destinations = wire.Full
	}
	*p = value
	return nil
}

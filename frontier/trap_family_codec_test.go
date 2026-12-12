package frontier

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"testing"

	"github.com/golang/snappy"
	"github.com/stretchr/testify/require"
)

func compactTrapFixture() TrapFamily {
	f := TrapFamily{ID: "synthetic", Signature: make([]uint64, 64), SitePatterns: map[string][]uint64{}}
	for n := range f.Signature {
		f.Signature[n] = uint64(n) * 0x9e3779b97f4a7c15
	}
	for n := 0; n < 4096; n++ {
		v := uint64(n) * 0x9e3779b97f4a7c15
		f.Patterns = append(f.Patterns, v)
		f.URLs = append(f.URLs, v+1)
		f.Destinations = append(f.Destinations, fmt.Sprintf("destination-%d.test", n))
	}
	for n := 0; n < 100; n++ {
		site := fmt.Sprintf("member-%d.test", n)
		f.SitePatterns[site] = append([]uint64(nil), f.Patterns[:16]...)
		f.Observations = append(f.Observations, TrapMeasurement{Site: site, URI: "http://" + site + "/page", Novelty: .125, Redundancy: .75, FreshLinks: .25, CrossSiteLinks: .5, Links: 16})
	}
	return f
}

func TestCompactTrapFamilyRejectsHiddenFieldsAndTrailingData(t *testing.T) {
	for _, plain := range []string{`{"id":"synthetic","body":"harmless unexpected text"}`, `{} {}`, `{"patterns":"AQ=="}`} {
		payload := []byte(plain)
		raw := make([]byte, 12)
		copy(raw, []byte{0xd7, 'D', 'F', 3})
		binary.BigEndian.PutUint32(raw[4:8], uint32(len(payload)))
		binary.BigEndian.PutUint32(raw[8:12], crc32.ChecksumIEEE(payload))
		raw = append(raw, snappy.Encode(nil, payload)...)
		_, err := decodeCompactTrapFamily(raw)
		require.Error(t, err)
		_, err = decodeStored("trap/family/synthetic", raw)
		require.Error(t, err)
	}
}

func TestCompactTrapFamilyExactRoundTrip(t *testing.T) {
	for _, f := range []TrapFamily{{}, {ID: "empty", Signature: []uint64{}, URLs: []uint64{}, Patterns: []uint64{}, SitePatterns: map[string][]uint64{"nil": nil, "empty": {}}, Destinations: []string{}, Observations: []TrapMeasurement{}}, compactTrapFixture()} {
		raw, err := encodeCompactTrapFamily(f)
		require.NoError(t, err)
		got, err := decodeCompactTrapFamily(raw)
		require.NoError(t, err)
		require.Equal(t, f, got)
		for _, pos := range []int{0, 3, 4, 8, 12, len(raw) - 1} {
			bad := append([]byte(nil), raw...)
			bad[pos] ^= 0xff
			_, err = decodeCompactTrapFamily(bad)
			require.Error(t, err)
		}
	}
	_, err := trapValues([]byte{1})
	require.Error(t, err)
}

func FuzzCompactTrapFamily(f *testing.F) {
	raw, _ := encodeCompactTrapFamily(compactTrapFixture())
	f.Add(raw)
	f.Add([]byte{0xd7, 'D', 'F', 3})
	f.Fuzz(func(t *testing.T, raw []byte) {
		decoded, err := decodeCompactTrapFamily(raw)
		if err != nil {
			return
		}
		roundtrip, err := encodeCompactTrapFamily(decoded)
		require.NoError(t, err)
		again, err := decodeCompactTrapFamily(roundtrip)
		require.NoError(t, err)
		require.Equal(t, decoded, again)
	})
}

func BenchmarkTrapFamilyCodec(b *testing.B) {
	f := compactTrapFixture()
	for _, name := range []string{"legacy", "compact"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			var size int
			for n := 0; n < b.N; n++ {
				var raw []byte
				var got TrapFamily
				var err error
				if name == "legacy" {
					raw, err = json.Marshal(f)
					if err == nil {
						raw, err = encodeFamily(raw)
					}
					if err == nil {
						var decoded []byte
						decoded, err = decodeFamily(raw)
						if err == nil {
							err = json.Unmarshal(decoded, &got)
						}
					}
				} else {
					raw, err = encodeCompactTrapFamily(f)
					if err == nil {
						got, err = decodeCompactTrapFamily(raw)
					}
				}
				if err != nil {
					b.Fatal(err)
				}
				if len(got.URLs) != len(f.URLs) {
					b.Fatal("lost fingerprints")
				}
				size = len(raw)
			}
			b.ReportMetric(float64(size), "stored-B/record")
		})
	}
}

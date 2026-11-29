package frontier

import (
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"testing"
)

// Synthetic bounded family evidence; no production bodies or destinations.
func BenchmarkFamilyPersistence(b *testing.B) {
	for _, ns := range []string{"trap", "repeated"} {
		for _, unchanged := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/unchanged-%t", ns, unchanged), func(b *testing.B) {
				b.StopTimer()
				s, e := OpenStore(StoreParams{Path: b.TempDir()})
				if e != nil {
					b.Fatal(e)
				}
				defer s.Close()
				type observation struct {
					Site      string   `json:"site"`
					Signature []uint64 `json:"signature"`
					Novelty   float64  `json:"novelty"`
					Sequence  int      `json:"sequence"`
				}
				obs := make([]observation, 100)
				for i := range obs {
					obs[i] = observation{Site: fmt.Sprintf("fixture-%d.test", i%7), Signature: make([]uint64, 64), Novelty: 0.1, Sequence: i}
					for j := range obs[i].Signature {
						obs[i].Signature[j] = uint64(j*179423 + 11)
					}
				}
				key := ns + "/family/synthetic"
				raw, _ := json.Marshal(obs)
				b.SetBytes(int64(len(raw)))
				b.ReportAllocs()
				if e = s.db.Update(func(tx *badger.Txn) error { return write(tx, key, obs) }); e != nil {
					b.Fatal(e)
				}
				beforeSize, _ := physicalBytes(s.params.Path)
				_, before := repeatedProcessWrites()
				b.StartTimer()
				for n := 0; n < b.N; n++ {
					if !unchanged {
						obs[0].Sequence = n
					}
					if e = s.db.Update(func(tx *badger.Txn) error { return write(tx, key, obs) }); e != nil {
						b.Fatal(e)
					}
				}
				b.StopTimer()
				_, after := repeatedProcessWrites()
				b.ReportMetric(float64(after-before)/float64(b.N), "written-bytes/op")
				afterSize, _ := physicalBytes(s.params.Path)
				b.ReportMetric(float64(afterSize-beforeSize)/float64(b.N), "growth-bytes/op")
				if e = s.db.View(func(tx *badger.Txn) error { var actual []observation; return read(tx, key, &actual) }); e != nil {
					b.Fatal(e)
				}
			})
		}
	}
}

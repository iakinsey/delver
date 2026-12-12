package frontier

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
)

// Opt-in, read-only inventory of a closed private metadata fixture. This emits
// encoding counts only, never family identities, fingerprints or page content.
func BenchmarkCapturedEvidenceEncodingInventory(b *testing.B) {
	path, err := filepath.Abs(os.Getenv("DELVER_FRONTIERLAB_EVIDENCE"))
	if err != nil {
		b.Fatal(err)
	}
	if os.Getenv("DELVER_FRONTIERLAB_EVIDENCE") == "" || !strings.Contains(path, "delver-validation/") {
		b.Fatal("closed private evidence fixture required")
	}
	db, err := badger.Open(frontierOptions(path, 32).WithReadOnly(true))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	for n := 0; n < b.N; n++ {
		counts := map[string]int64{}
		err = db.View(func(tx *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			opts.Prefix = []byte("trap/family/")
			it := tx.NewIterator(opts)
			defer it.Close()
			for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix); it.Next() {
				if err := it.Item().Value(func(raw []byte) error {
					kind := "json"
					if compactTrapEncoding(raw) {
						kind = "compact"
					} else if len(raw) > 0 && raw[0] == 0xd7 {
						kind = "compressed-json"
					}
					counts[kind]++
					return nil
				}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
		raw, err := json.Marshal(counts)
		if err != nil {
			b.Fatal(err)
		}
		b.Log(string(raw))
	}
}

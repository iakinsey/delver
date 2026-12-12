package frontier

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func projectionCaptureFiles(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	out := map[string]interface{}{}
	err := filepath.Walk(path, func(name string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			rel, _ := filepath.Rel(path, name)
			out[rel] = [2]int64{info.Size(), info.ModTime().UnixNano()}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func TestOfflineRepeatedProjectionUsesReadOnlyLockAndCurrentPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frontier")
	db, err := badger.Open(frontierOptions(path, 16).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var output bytes.Buffer
	if _, err = ExportOfflineRepeatedProjection(context.Background(), path, 128, p.RecoveryPolicy(), &output); err == nil {
		db.Close()
		t.Fatal("read-only exporter bypassed active writer")
	}
	err = db.Update(func(tx *badger.Txn) error {
		for k, v := range map[string]interface{}{"repeated/revision": 9, "repeated/projected": 7, "repeated/projection/00000000000000000008": repetition.Update{Revision: 8, Host: &repetition.Host{Host: "allowed.test", Site: "allowed.test", URI: "http://allowed.test/"}, Families: []repetition.Family{{ID: "family", Sites: 3, Confirmed: true}}}, "repeated/projection/00000000000000000009": repetition.Update{Revision: 9, Host: &repetition.Host{Host: "blocked.test", Site: "blocked.test", URI: "http://blocked.test/"}, Families: []repetition.Family{{ID: "family", Sites: 4, Confirmed: true}}}} {
			raw, e := json.Marshal(v)
			if e != nil {
				return e
			}
			if e = tx.Set([]byte(k), raw); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	_, _ = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	before := projectionCaptureFiles(t, path)
	proof, err := ExportOfflineRepeatedProjection(context.Background(), path, 128, p.RecoveryPolicy(), &output)
	if err != nil {
		t.Fatal(err)
	}
	if proof.Revision != 9 || proof.Projected != 7 || proof.Sampled != 2 || proof.Exported != 1 || proof.Excluded != 1 || proof.UniqueFamilies != 1 {
		t.Fatal(proof)
	}
	if bytes.Contains(output.Bytes(), []byte("blocked.test")) {
		t.Fatal("current block escaped capture")
	}
	if after := projectionCaptureFiles(t, path); !reflect.DeepEqual(before, after) {
		t.Fatal("read-only capture changed source", before, after)
	}
}
func TestOfflineRepeatedProjectionRejectsUndeclaredBodyData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frontier")
	db, err := badger.Open(frontierOptions(path, 16).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(tx *badger.Txn) error {
		return tx.Set([]byte("repeated/projection/00000000000000000001"), []byte(`{"revision":1,"body":"synthetic content must not leave source"}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var output bytes.Buffer
	if _, err = ExportOfflineRepeatedProjection(context.Background(), path, 128, p.RecoveryPolicy(), &output); err == nil || output.Len() != 0 {
		t.Fatal("undeclared body exported", err)
	}
}

func TestOfflineRepeatedSummariesExportOnlyTypedProjectionFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frontier")
	db, err := badger.Open(frontierOptions(path, 16).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(tx *badger.Txn) error {
		f := repetition.FamilyState{Family: repetition.Family{ID: "family", Sites: 3, Confirmed: true, Representative: "http://good.test/"}, Evidence: []repetition.Evidence{{Site: "good.test", Observation: repetition.Observation{URI: "http://good.test/page"}}}}
		if err := write(tx, "repeated/family/family", f); err != nil {
			return err
		}
		return write(tx, "repeated/site/good.test", repetition.SiteState{Host: repetition.Host{Host: "good.test", Site: "good.test", URI: "http://good.test/", Family: "family"}})
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	before := projectionCaptureFiles(t, path)
	var output bytes.Buffer
	proof, err := ExportOfflineRepeatedSummaries(context.Background(), path, 64, p.RecoveryPolicy(), &output)
	if err != nil {
		t.Fatal(err)
	}
	if proof.Families != 1 || proof.Hosts != 1 || proof.Exported != 2 {
		t.Fatal(proof)
	}
	if bytes.Contains(output.Bytes(), []byte("prototype")) || bytes.Contains(output.Bytes(), []byte("evidence")) {
		t.Fatal("full detector state escaped summary export")
	}
	if after := projectionCaptureFiles(t, path); !reflect.DeepEqual(before, after) {
		t.Fatal("summary export changed source")
	}
}

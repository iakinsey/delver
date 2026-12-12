package main

// resetScreen only restores the explicitly disposable offline fixture's journal
// namespaces. It is not exposed through Delver and cannot select production roots.
import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	lab "github.com/iakinsey/delver/frontiercodec"
)

func resetScreen(cold, output string) error {
	path, err := filepath.Abs(cold)
	if err != nil {
		return err
	}
	if filepath.Base(path) != "working" {
		return errors.New("disposable working fixture required")
	}
	raw, err := os.ReadFile(filepath.Join(path, "complete.json"))
	if err != nil {
		return err
	}
	var proof struct {
		Complete bool   `json:"complete"`
		Scope    string `json:"scope"`
	}
	if err = json.Unmarshal(raw, &proof); err != nil {
		return err
	}
	if !proof.Complete || proof.Scope != "closed isolated cold request/lifecycle fixture only; no worker migration or durable production acknowledgment" {
		return errors.New("verified offline fixture proof required")
	}
	raw, err = os.ReadFile(filepath.Join(path, "cold", "manifest.json"))
	if err != nil {
		return err
	}
	var m lab.Manifest
	if err = json.Unmarshal(raw, &m); err != nil {
		return err
	}
	if err = m.Validate(); err != nil {
		return err
	}
	var deleted int64
	for _, owner := range m.Owners {
		e, err := lab.OpenPebble(filepath.Join(path, "cold", owner.Directory), (32<<20)/int64(len(m.Owners)))
		if err != nil {
			return err
		}
		for _, prefix := range []string{"resident/journal/", "resident/receipt/", "resident/latest/"} {
			for {
				rows, err := e.Scan(context.Background(), []byte(prefix), nil, 128)
				if err != nil {
					e.Close()
					return err
				}
				if len(rows) == 0 {
					break
				}
				var mutations []lab.Mutation
				for _, row := range rows {
					mutations = append(mutations, lab.Mutation{Record: lab.Record{Key: row.Key}, Delete: true})
				}
				if err = e.Commit(context.Background(), mutations); err != nil {
					e.Close()
					return err
				}
				deleted += int64(len(rows))
			}
		}
		if err = e.Commit(context.Background(), []lab.Mutation{{Record: lab.Record{Key: []byte("resident/source")}, Delete: true}, {Record: lab.Record{Key: []byte("resident-append/projected-sequence")}, Delete: true}}); err != nil {
			e.Close()
			return err
		}
		if err = e.Close(); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(map[string]interface{}{"scope": "reset only disposable captured-fixture journal state; cold records/exact identities/import receipts unchanged", "deleted_event_keys": deleted, "source_sha256": m.SourceSHA256})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(encoded); err != nil {
		return err
	}
	return f.Sync()
}

package frontier

// Offline extraction for maintenance reproduction. This opens a settled capture
// read-only WITH Badger's normal shared lock; it cannot open an active writer or
// initialize/migrate the original Store. Only declared projection metadata leaves.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"io"
)

type RepeatedProjectionCapture struct {
	Revision       int64 `json:"revision"`
	Projected      int64 `json:"projected"`
	Sampled        int   `json:"sampled"`
	Exported       int   `json:"exported"`
	Excluded       int   `json:"excluded_by_current_policy"`
	Bytes          int64 `json:"metadata_bytes"`
	Hosts          int   `json:"host_updates"`
	Families       int   `json:"family_updates"`
	UniqueHosts    int   `json:"distinct_hosts"`
	UniqueFamilies int   `json:"distinct_families"`
}

func ExportOfflineRepeatedProjection(ctx context.Context, path string, limit int, policy protection.RecoveryPolicy, destination io.Writer) (out RepeatedProjectionCapture, err error) {
	if path == "" || limit < 1 || limit > 128 || destination == nil {
		return out, errors.New("settled capture, output and limit 1–128 required")
	}
	if err = policy.Validate(); err != nil {
		return out, err
	}
	db, err := badger.Open(frontierOptions(path, 32).WithReadOnly(true).WithLogger(nil))
	if err != nil {
		return out, err
	}
	defer func() {
		if e := db.Close(); err == nil {
			err = e
		}
	}()
	matcher := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	hosts, families := map[string]bool{}, map[string]bool{}
	encoder := json.NewEncoder(destination)
	err = db.View(func(tx *badger.Txn) error {
		for key, target := range map[string]*int64{"repeated/revision": &out.Revision, "repeated/projected": &out.Projected} {
			item, e := tx.Get([]byte(key))
			if errors.Is(e, badger.ErrKeyNotFound) {
				continue
			}
			if e != nil {
				return e
			}
			if e = item.Value(func(raw []byte) error { return json.Unmarshal(raw, target) }); e != nil {
				return e
			}
		}
		prefix := []byte("repeated/projection/")
		options := badger.DefaultIteratorOptions
		options.Prefix = prefix
		options.PrefetchValues = false
		iter := tx.NewIterator(options)
		defer iter.Close()
		for iter.Seek(prefix); iter.ValidForPrefix(prefix) && out.Sampled < limit; iter.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			item := iter.Item()
			key := string(item.KeyCopy(nil))
			if item.ValueSize() > 8<<20 {
				return fmt.Errorf("projection item exceeds 8 MiB metadata bound")
			}
			raw, e := item.ValueCopy(nil)
			if e != nil {
				return e
			}
			out.Sampled++
			out.Bytes += int64(len(raw))
			if out.Bytes > 64<<20 {
				return errors.New("projection sample exceeds 64 MiB")
			}
			if e = ValidateReplayDetectorRecord(key, raw); e != nil {
				return e
			}
			_, changed, e := protection.SanitizeJSON(raw, matcher)
			if e != nil {
				return e
			}
			if changed {
				out.Excluded++
				continue
			}
			var u repetition.Update
			if e = json.Unmarshal(raw, &u); e != nil {
				return e
			}
			out.Hosts += len(u.Hosts)
			for _, h := range u.Hosts {
				key := h.Host
				if key == "" {
					key = h.Site
				}
				hosts[key] = true
			}
			if u.Host != nil {
				out.Hosts++
				key := u.Host.Host
				if key == "" {
					key = u.Host.Site
				}
				hosts[key] = true
			}
			out.Families += len(u.Families)
			for _, f := range u.Families {
				families[f.ID] = true
			}
			if e = encoder.Encode(ReplayDetectorRecord{Key: key, Value: raw, ExpiresAt: item.ExpiresAt()}); e != nil {
				return e
			}
			out.Exported++
		}
		return nil
	})
	out.UniqueHosts, out.UniqueFamilies = len(hosts), len(families)
	return out, err
}

// ExportOfflineRepeatedSummaries derives projection inputs from actual retained
// family/site summaries. It does not claim to reconstruct historical event order.
// Profiles and observation windows are validated but never exported.
func ExportOfflineRepeatedSummaries(ctx context.Context, path string, limit int, policy protection.RecoveryPolicy, destination io.Writer) (out RepeatedProjectionCapture, err error) {
	if path == "" || limit < 1 || limit > 128 || destination == nil {
		return out, errors.New("settled capture and bounded output required")
	}
	if err = policy.Validate(); err != nil {
		return out, err
	}
	db, err := badger.Open(frontierOptions(path, 32).WithReadOnly(true).WithLogger(nil))
	if err != nil {
		return out, err
	}
	defer func() {
		if e := db.Close(); err == nil {
			err = e
		}
	}()
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	encoder := json.NewEncoder(destination)
	err = db.View(func(tx *badger.Txn) error {
		for _, prefix := range []string{"repeated/family/", "repeated/site/"} {
			options := badger.DefaultIteratorOptions
			options.Prefix = []byte(prefix)
			options.PrefetchValues = false
			iter := tx.NewIterator(options)
			sampled := 0
			for iter.Seek([]byte(prefix)); iter.ValidForPrefix([]byte(prefix)) && sampled < limit; iter.Next() {
				if err := ctx.Err(); err != nil {
					iter.Close()
					return err
				}
				sampled++
				out.Sampled++
				item := iter.Item()
				key := string(item.KeyCopy(nil))
				var raw []byte
				e := item.Value(func(value []byte) error { var err error; raw, err = replayDecodedCopy(key, value); return err })
				if e != nil {
					iter.Close()
					return e
				}
				out.Bytes += int64(len(raw))
				if len(raw) > 8<<20 || out.Bytes > 64<<20 {
					iter.Close()
					return errors.New("summary sample exceeds metadata bound")
				}
				if e = ValidateReplayDetectorRecord(key, raw); e != nil {
					iter.Close()
					return e
				}
				_, changed, e := protection.SanitizeJSON(raw, match)
				if e != nil {
					iter.Close()
					return e
				}
				if changed {
					out.Excluded++
					continue
				}
				u := repetition.Update{Revision: int64(out.Exported + 1)}
				if prefix == "repeated/family/" {
					var f repetition.FamilyState
					if e = json.Unmarshal(raw, &f); e != nil {
						iter.Close()
						return e
					}
					if !f.Confirmed && f.Sites == 0 && f.Representative == "" {
						continue
					}
					u.Epoch = f.Epoch
					u.Families = []repetition.Family{f.Family}
					out.Families++
				} else {
					var h repetition.SiteState
					if e = json.Unmarshal(raw, &h); e != nil {
						iter.Close()
						return e
					}
					u.Epoch = h.Epoch
					u.Host = &h.Host
					out.Hosts++
				}
				encoded, e := json.Marshal(u)
				if e != nil {
					iter.Close()
					return e
				}
				e = encoder.Encode(ReplayDetectorRecord{Key: fmt.Sprintf("repeated/projection/snapshot-%020d", out.Exported+1), Value: encoded})
				if e != nil {
					iter.Close()
					return e
				}
				out.Exported++
			}
			iter.Close()
		}
		return nil
	})
	out.UniqueHosts, out.UniqueFamilies = out.Hosts, out.Families
	return out, err
}

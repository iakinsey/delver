package recovery

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"os"
	"path/filepath"
	"strings"
)

type copyJournal struct {
	Source      string `json:"source"`
	Replacement string `json:"replacement"`
	Obsolete    string `json:"obsolete"`
	Result      Result `json:"result"`
}

func writeJSON(path string, value interface{}) error {
	raw, e := json.MarshalIndent(value, "", "  ")
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".delver-recovery-journal-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(raw)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	return syncParent(path)
}
func recoverCopy(ctx context.Context, path, format string, policy protection.RecoveryPolicy, params *frontier.StoreParams) (*Result, error) {
	return recoverPreparedCopy(ctx, path, format, policy.Digest, "protection", func() (*Result, error) { result, e := Sanitize(ctx, path, format, policy, params); return &result, e })
}
func recoverPreparedCopy(ctx context.Context, path, format, digest, suffix string, changed func() (*Result, error)) (*Result, error) {
	proofPath := path + "." + suffix + "-proof.json"
	if raw, e := os.ReadFile(proofPath); e == nil {
		var result Result
		if json.Unmarshal(raw, &result) == nil && result.Policy == digest && result.Format == format && result.Unknown == 0 {
			current, e := FingerprintContext(ctx, path)
			if e == nil && current == result.After {
				return &result, nil
			}
		}
	}
	journalPath := path + "." + suffix + "-cleanup.json"
	raw, e := os.ReadFile(journalPath)
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var j copyJournal
	if e = json.Unmarshal(raw, &j); e != nil {
		return nil, e
	}
	scratch := filepath.Dir(j.Replacement)
	if j.Source != path || j.Obsolete != path+"."+suffix+"-obsolete" || filepath.Dir(scratch) != filepath.Dir(path) || !strings.HasPrefix(filepath.Base(scratch), ".delver-recovery-") || j.Result.Format != format {
		return nil, fmt.Errorf("invalid recovery-copy journal")
	}
	current, currentErr := FingerprintContext(ctx, path)
	obsolete, obsoleteErr := FingerprintContext(ctx, j.Obsolete)
	if currentErr == nil && current == j.Result.Before && os.IsNotExist(obsoleteErr) {
		if e = os.RemoveAll(scratch); e != nil {
			return nil, e
		}
		if e = os.Remove(journalPath); e != nil {
			return nil, e
		}
		return nil, syncParent(path)
	}
	if os.IsNotExist(currentErr) && obsoleteErr == nil && obsolete == j.Result.Before {
		replacement, e := FingerprintContext(ctx, j.Replacement)
		if e != nil {
			if os.IsNotExist(e) {
				if e = os.Rename(j.Obsolete, path); e != nil {
					return nil, e
				}
				os.RemoveAll(scratch)
				os.Remove(journalPath)
				return nil, syncParent(path)
			}
			return nil, e
		}
		if replacement != j.Result.After {
			return nil, fmt.Errorf("replacement digest mismatch; original retained")
		}
		if e = os.Rename(j.Replacement, path); e != nil {
			return nil, e
		}
		current = j.Result.After
		currentErr = nil
	}
	if currentErr != nil || current != j.Result.After {
		return nil, fmt.Errorf("cannot recover changed source copy")
	}
	if obsoleteErr == nil && obsolete != j.Result.Before {
		return nil, fmt.Errorf("obsolete copy digest mismatch")
	}
	if e = syncParent(path); e != nil {
		return nil, e
	}
	if e = os.RemoveAll(j.Obsolete); e != nil {
		return nil, e
	}
	if e = os.RemoveAll(scratch); e != nil {
		return nil, e
	}
	if e = os.Remove(journalPath); e != nil {
		return nil, e
	}
	if e = syncParent(path); e != nil {
		return nil, e
	}
	if j.Result.Policy != digest {
		next, e := changed()
		if e != nil {
			return nil, e
		}
		next.Before = j.Result.Before
		if e = writeJSON(proofPath, next); e != nil {
			return nil, e
		}
		return next, nil
	}
	j.Result.Unknown = 0
	j.Result.Matches = 0
	j.Result.Error = ""
	if e = writeJSON(proofPath, j.Result); e != nil {
		return nil, e
	}
	return &j.Result, nil
}

func replacePreparedCopy(ctx context.Context, path, next, suffix string, result Result) (Result, error) {
	if e := ctx.Err(); e != nil {
		return result, e
	}
	current, e := FingerprintContext(ctx, path)
	if e != nil {
		return result, e
	}
	if current != result.Before {
		return result, fmt.Errorf("recovery copy changed during preparation")
	}
	journal := path + "." + suffix + "-cleanup.json"
	obsolete := path + "." + suffix + "-obsolete"
	if _, e = os.Lstat(obsolete); !os.IsNotExist(e) {
		return result, fmt.Errorf("prior cleanup requires recovery")
	}
	if e = writeJSON(journal, copyJournal{Source: path, Replacement: next, Obsolete: obsolete, Result: result}); e != nil {
		return result, e
	}
	if e = os.Rename(path, obsolete); e != nil {
		return result, e
	}
	if e = os.Rename(next, path); e != nil {
		os.Rename(obsolete, path)
		return result, e
	}
	if e = syncParent(path); e != nil {
		return result, e
	}
	if e = os.RemoveAll(obsolete); e != nil {
		return result, e
	}
	if e = os.Remove(journal); e != nil {
		return result, e
	}
	if e = syncParent(path); e != nil {
		return result, e
	}
	result.Unknown = 0
	result.Matches = 0
	if e = writeJSON(path+"."+suffix+"-proof.json", result); e != nil {
		return result, e
	}
	return result, nil
}

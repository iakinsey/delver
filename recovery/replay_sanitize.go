package recovery

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
)

// SanitizeReplayDatabase uses the ordinary storage-owned purge protocol. It
// never filters individual serialized rows or invents replacement parameters.
// The captured original path must differ from the explicit isolated copy.
func SanitizeReplayDatabase(ctx context.Context, path, dataset string, parameters json.RawMessage, policy protection.RecoveryPolicy) error {
	_, err := SanitizeReplayDatabaseChecked(ctx, path, dataset, parameters, policy, nil)
	return err
}

// Checked returns the checksum/privacy/protection census from the verification
// pass, avoiding an additional full database walk solely to collect evidence.
func SanitizeReplayDatabaseChecked(ctx context.Context, path, dataset string, parameters json.RawMessage, policy protection.RecoveryPolicy, progress func(int64)) (result ReplayMetadataAudit, err error) {
	if e := policy.Validate(); e != nil {
		return result, e
	}
	var owner struct {
		Path string `json:"path"`
	}
	if e := json.Unmarshal(parameters, &owner); e != nil {
		return result, e
	}
	if owner.Path == "" {
		return result, fmt.Errorf("captured resource parameters required")
	}
	source, e := filepath.Abs(owner.Path)
	if e != nil {
		return result, e
	}
	target, e := filepath.Abs(path)
	if e != nil {
		return result, e
	}
	if source == target {
		return result, fmt.Errorf("refusing to sanitize the original resource")
	}
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	switch dataset {
	case "frontier":
		var params frontier.StoreParams
		if e = json.Unmarshal(parameters, &params); e != nil {
			return result, e
		}
		params.Path = path
		s, e := frontier.OpenStore(params)
		if e != nil {
			return result, e
		}
		e = s.PurgeMatching(ctx, match)
		ce := s.Close()
		if e != nil {
			return result, e
		}
		if ce != nil {
			return result, ce
		}
	case "requests":
		var params queue.CrawlQueueParams
		if e = json.Unmarshal(parameters, &params); e != nil {
			return result, e
		}
		params.Path = path
		q, e := queue.NewCrawlQueue(params)
		if e != nil {
			return result, e
		}
		s := q.(interface {
			PurgeMatching(context.Context, func(string) bool) error
			VerifyNoMatches(context.Context, func(string) bool) error
			Close() error
		})
		e = s.PurgeMatching(ctx, match)
		ce := s.Close()
		if e != nil {
			return result, e
		}
		if ce != nil {
			return result, ce
		}
	default:
		return result, fmt.Errorf("unsupported replay sanitization resource")
	}
	result, err = AuditReplayMetadata(ctx, path, dataset, progress, policy)
	if err == nil && result.BlockedRecords != 0 {
		err = fmt.Errorf("replay cleanup left %d policy-matching metadata records", result.BlockedRecords)
	}
	return
}

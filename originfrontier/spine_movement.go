package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

// SpineHandoff fences one physical owner. The existing workspace operation must
// quiesce its deliveries before freezing and publish the new manifest afterward.
// This record does not authorize a production cutover by itself.
type SpineHandoff struct {
	Token            string
	Epoch            uint64
	Frozen           bool
	ProtectionDigest string
}

// ResumeFrozenSpineStore reopens only the exact durable handoff after a crash.
// It permits export/recovery administration, never ordinary scheduling or writes.
func ResumeFrozenSpineStore(path string, h SpineHandoff, buckets []int, cacheMiB int, policy *protection.Policy) (*SpineStore, error) {
	if !h.Frozen || h.Token == "" || h.Epoch == 0 {
		return nil, ErrFenced
	}
	return openSpineStore(path, h.Token, buckets, cacheMiB, policy, &h)
}

func readSpineHandoff(db *pebble.DB) (SpineHandoff, error) {
	var h SpineHandoff
	raw, c, err := db.Get([]byte("owner/handoff"))
	if errors.Is(err, pebble.ErrNotFound) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	defer c.Close()
	err = json.Unmarshal(raw, &h)
	if err == nil && (h.Token == "" || h.Epoch == 0 || len(h.ProtectionDigest) != 64) {
		return h, ErrFenced
	}
	return h, err
}

// Freeze is serialized by the existing shard command loop and acknowledged only
// after Sync. Already queued writes behind it reject, as do scheduling reads.
func (s *SpineStore) Freeze(ctx context.Context) (SpineHandoff, error) {
	var h SpineHandoff
	if err := ctx.Err(); err != nil {
		return h, err
	}
	if err := s.dropColdSnapshot(); err != nil {
		return h, err
	}
	result := s.submit(ctx, spineRequest{administrative: true, apply: func(v *spineView, b *pebble.Batch) error {
		var err error
		h, err = readSpineHandoff(s.db)
		if err != nil {
			return err
		}
		if h.Token != "" && h.Token != s.token {
			return ErrFenced
		}
		if h.Frozen {
			return errSpineAlreadyCommitted
		}
		if h.Epoch == ^uint64(0) {
			return errors.New("spine ownership epoch exhausted")
		}
		h.Token = s.token
		h.Epoch++
		h.Frozen = true
		h.ProtectionDigest = s.policy.RecoveryPolicy().Digest
		raw, err := json.Marshal(h)
		if err != nil {
			return err
		}
		if err = b.Set([]byte("owner/handoff"), raw, nil); err != nil {
			return err
		}
		if err = s.requireFormat(b, 7); err != nil {
			return err
		}
		v.Frozen = true
		return nil
	}})
	return h, result.err
}

// ExportFrozen uses Pebble's supported checkpoint, including the WAL. It never
// copies changing files behind the engine's lock. The destination must be new.
func (s *SpineStore) ExportFrozen(ctx context.Context, path string, h SpineHandoff) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	v, err := s.acquireSpineView(true)
	if err != nil {
		return err
	}
	defer v.reader.release()
	actual, err := readSpineHandoff(s.db)
	if err != nil {
		return err
	}
	if !v.Frozen || !h.Frozen || actual != h || s.token != h.Token {
		return ErrFenced
	}
	if h.ProtectionDigest != s.policy.RecoveryPolicy().Digest {
		return protection.ErrChanged
	}
	if err = s.verifyMovementProtection(ctx); err != nil {
		return err
	}
	if err = s.db.Checkpoint(path, pebble.WithFlushedWAL()); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if h.ProtectionDigest != s.policy.RecoveryPolicy().Digest {
		return protection.ErrChanged
	}
	return nil
}

// Reuse the bounded purge verifiers; a matching policy digest alone does not
// prove that newly blocked records have already been physically removed.
func (s *SpineStore) verifyMovementProtection(ctx context.Context) error {
	if err := s.policy.HealthError(); err != nil {
		return err
	}
	b := &SpinePageBackend{Store: s}
	match := func(raw string) bool {
		// Purge visitors also pass ordinary metadata strings to the matcher.
		// Invalid metadata is not a destination; embedded URLs are extracted by
		// the existing protection.References/SanitizeJSON implementations.
		u, err := url.Parse(raw)
		return err == nil && u.Hostname() != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) && len(s.policy.Match(raw)) > 0
	}
	var active int64
	for {
		next, _, _, _, done, err := b.Cleanup(ctx, active, match, false)
		if err != nil {
			return err
		}
		if done {
			break
		}
		if next <= active {
			return errors.New("spine movement active audit did not advance")
		}
		active = next
	}
	var failed int64
	slot := -1
	for {
		next, nextSlot, _, done, err := b.CleanupFailed(ctx, failed, slot, match, false)
		if err != nil {
			return err
		}
		if done {
			break
		}
		if next < failed || next == failed && nextSlot <= slot {
			return errors.New("spine movement failed-record audit did not advance")
		}
		failed, slot = next, nextSlot
	}
	if err := s.cleanLifecycleMetadata(ctx, match, false); err != nil {
		return err
	}
	if err := s.CleanupCompactEvidence(ctx, match, false); err != nil {
		return err
	}
	var metadata uint64
	for {
		next, _, done, err := b.CleanupMetadata(ctx, metadata, match, false)
		if err != nil {
			return err
		}
		if done {
			break
		}
		if next <= metadata {
			return errors.New("spine movement metadata audit did not advance")
		}
		metadata = next
	}
	var routing uint64
	for {
		next, _, done, err := s.CleanupRouting(ctx, routing, match, false)
		if err != nil {
			return err
		}
		if done {
			break
		}
		if next <= routing {
			return errors.New("spine movement routing audit did not advance")
		}
		routing = next
	}
	policy := s.policy.RecoveryPolicy()
	accountingCtx, selector, err := withNativeAccountingTargets(ctx, policy.Entries, policy.Targets)
	if err != nil {
		return err
	}
	selector.active = selector
	selector.fence = s.policy.WriteFence()
	var accounting uint64
	for {
		next, _, done, err := b.CleanupURLAccounting(accountingCtx, accounting, match, false)
		if err != nil {
			return err
		}
		if done {
			break
		}
		if next <= accounting {
			return errors.New("spine movement URL accounting audit did not advance")
		}
		accounting = next
	}
	return s.policy.HealthError()
}

// AdoptFrozenSpineStore changes the token in an exported frozen checkpoint.
// The source remains durably frozen, so its old token cannot resume scheduling.
// Repeating adoption with the same handoff and token is idempotent.
func AdoptFrozenSpineStore(ctx context.Context, path, newToken string, h SpineHandoff, cacheMiB int, policy *protection.Policy) (*SpineStore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if policy == nil || cacheMiB < 1 || cacheMiB > 1024 || newToken == "" || newToken == h.Token || h.Token == "" || !h.Frozen || h.Epoch == 0 || h.Epoch == ^uint64(0) || h.ProtectionDigest != policy.RecoveryPolicy().Digest {
		return nil, ErrFenced
	}
	// Let the engine recognize its manifest format; never create a missing export.
	db, err := pebble.Open(path, &pebble.Options{ErrorIfNotExists: true, CacheSize: 1 << 20, MemTableSize: 1 << 20, MemTableStopWritesThreshold: 2})
	if err != nil {
		return nil, err
	}
	var buckets []int
	err = func() error {
		format, closeFormat, err := db.Get([]byte("format"))
		if err != nil {
			return err
		}
		version, valid := spineFormatVersion(format)
		supported := valid && version >= 7 && version != 12 && version != 13
		closeFormat.Close()
		if !supported {
			return errors.New("unsupported frozen spine format")
		}
		actual, err := readSpineHandoff(db)
		if err != nil {
			return err
		}
		raw, c, err := db.Get([]byte("buckets"))
		if err != nil {
			return err
		}
		err = json.Unmarshal(raw, &buckets)
		c.Close()
		if err != nil {
			return err
		}
		owner, c, err := db.Get([]byte("owner"))
		if err != nil {
			return err
		}
		token := string(owner)
		c.Close()
		if token == newToken && !actual.Frozen && actual.Token == newToken && actual.Epoch == h.Epoch+1 && actual.ProtectionDigest == h.ProtectionDigest {
			return nil
		}
		if token != h.Token || actual != h {
			return ErrFenced
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		actual.Token = newToken
		actual.Epoch++
		actual.Frozen = false
		encoded, err := json.Marshal(actual)
		if err != nil {
			return err
		}
		b := db.NewBatch()
		defer b.Close()
		if err = b.Set([]byte("owner"), []byte(newToken), nil); err != nil {
			return err
		}
		if err = b.Set([]byte("owner/handoff"), encoded, nil); err != nil {
			return err
		}
		return b.Commit(pebble.Sync)
	}()
	err = errors.Join(err, db.Close())
	if err != nil {
		return nil, err
	}
	if h.ProtectionDigest != policy.RecoveryPolicy().Digest {
		return nil, protection.ErrChanged
	}
	return OpenSpineStore(path, newToken, buckets, cacheMiB, policy)
}

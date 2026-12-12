package frontiercodec

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/iakinsey/delver/site"
)

func decodeManifest(raw []byte, m *Manifest) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(m); err != nil {
		return err
	}
	var extra interface{}
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("trailing manifest data")
	}
	return nil
}

const VirtualBuckets = 4096

type Owner struct {
	Shard     int    `json:"shard"`
	Epoch     uint64 `json:"epoch"`
	Directory string `json:"directory"`
}

const evidenceReceiptScope = "fetch-path-v1"

type Manifest struct {
	SanitizedTrapCleanup bool                   `json:"sanitized_trap_cleanup,omitempty"`
	TrapEvents           bool                   `json:"trap_events,omitempty"`
	RepeatedFrames       bool                   `json:"repeated_frames,omitempty"`
	DetectorFormat       int                    `json:"detector_format,omitempty"`
	EvidenceReceiptScope string                 `json:"evidence_receipt_scope,omitempty"`
	Version              int                    `json:"version"`
	AllocationBase       uint64                 `json:"allocation_base"`
	Engine               string                 `json:"engine"`
	SourceSHA256         string                 `json:"source_sha256"`
	BudgetBytes          int64                  `json:"budget_bytes"`
	Buckets              [VirtualBuckets]uint16 `json:"buckets"`
	Owners               []Owner                `json:"owners"`
}

func NewManifest(engine, source string, shards int, budget int64) (Manifest, error) {
	m := Manifest{Version: 6, EvidenceReceiptScope: evidenceReceiptScope, AllocationBase: NewIDBase, Engine: engine, SourceSHA256: source, BudgetBytes: budget}
	if shards != 1 && shards != 2 && shards != 4 && shards != 8 {
		return m, errors.New("physical shards must be 1, 2, 4, or 8")
	}
	if engine != "badger" && engine != "pebble" && engine != "sqlite" {
		return m, errors.New("unknown engine")
	}
	if raw, err := hex.DecodeString(source); err != nil || len(raw) != 32 {
		return m, errors.New("verified source SHA256 required")
	}
	if budget < 16<<20 || budget > 1024<<20 {
		return m, errors.New("total budget must be 16–1024 MiB")
	}
	for i := range m.Buckets {
		m.Buckets[i] = uint16(i % shards)
	}
	for i := 0; i < shards; i++ {
		m.Owners = append(m.Owners, Owner{i, 1, fmt.Sprintf("shard-%02d", i)})
	}
	return m, nil
}

func (m Manifest) Validate() error {
	if m.DetectorFormat != 0 && m.DetectorFormat != 1 && m.DetectorFormat != 2 {
		return errors.New("unsupported native detector format")
	}
	// Format 6 distinguishes legitimate better-path outcomes within a retained
	// request generation. Pre-6 experimental receipts cannot safely acknowledge
	// those outcomes. They must not be silently reused or opened by old binaries.
	if m.EvidenceReceiptScope != "" && m.EvidenceReceiptScope != evidenceReceiptScope {
		return errors.New("unsupported native evidence receipt scope")
	}
	if m.Version != 6 && m.Version != 7 && m.Version != 8 || m.Version == 6 && (m.RepeatedFrames || m.TrapEvents) || m.Version == 7 && (!m.RepeatedFrames || m.TrapEvents) || m.Version == 8 && !m.TrapEvents {
		return errors.New("unsupported frontier laboratory format")
	}
	if m.TrapEvents && (m.DetectorFormat != 2 || m.Engine == "sqlite") {
		return errors.New("compact trap events require native KV format2")
	}
	if m.RepeatedFrames && (m.DetectorFormat != 2 || m.Engine == "sqlite") {
		return errors.New("repeated frames require native KV detector format2")
	}
	if m.AllocationBase < NewIDBase || m.AllocationBase > math.MaxInt64-(VirtualBuckets*IDRangeSize-1) {
		return errors.New("invalid or exhausted imported-ID allocation floor")
	}
	if _, err := NewManifest(m.Engine, m.SourceSHA256, len(m.Owners), m.BudgetBytes); err != nil {
		return err
	}
	for i, owner := range m.Owners {
		if owner.Shard != i || owner.Epoch == 0 || owner.Directory == "." || owner.Directory == ".." || owner.Directory == "" || filepath.IsAbs(owner.Directory) || filepath.Clean(owner.Directory) != owner.Directory || strings.Contains(owner.Directory, string(filepath.Separator)) {
			return errors.New("invalid physical shard owner")
		}
		for j := 0; j < i; j++ {
			if owner.Directory == m.Owners[j].Directory {
				return errors.New("duplicate shard directory")
			}
		}
	}
	for _, shard := range m.Buckets {
		if int(shard) >= len(m.Owners) {
			return errors.New("virtual bucket has no owner")
		}
	}
	return nil
}

func (m Manifest) RouteSite(raw string) (Owner, error) {
	key := site.Key(raw)
	if key == "" {
		return Owner{}, errors.New("canonical site required")
	}
	return m.route("site\x00" + key), nil
}
func (m Manifest) RouteFamily(id string) (Owner, error) {
	if !(strings.HasPrefix(id, "trap/family/") && len(id) > len("trap/family/")) && !(strings.HasPrefix(id, "repeated/family/") && len(id) > len("repeated/family/")) || strings.ContainsAny(id, "\x00\r\n") {
		return Owner{}, errors.New("typed durable family key required")
	}
	return m.route("family\x00" + id), nil
}

// Repeated structural bands reference BUCKETS, not families. A bucket's bounded
// family list and its band entries share this explicitly separate ownership.
func (m Manifest) RouteStructuralBucket(id string) (Owner, error) {
	if !strings.HasPrefix(id, "repeated/bucket/") || len(id) <= len("repeated/bucket/") || strings.ContainsAny(id, "\x00\r\n") {
		return Owner{}, errors.New("typed repeated bucket key required")
	}
	return m.route("structure\x00" + id), nil
}

// Discovery transfer chunks are delivery-owned until admission. Their URL
// identities and subsequent pending work remain canonical-site-owned.
func (m Manifest) RouteDelivery(receipt string) (Owner, error) {
	if receipt == "" || len(receipt) > 512 || strings.ContainsAny(receipt, "\x00\r\n") {
		return Owner{}, errors.New("delivery identity required")
	}
	return m.route("family\x00stage-delivery/" + receipt), nil
}

func (m Manifest) RouteCanonicalSite(key string) (Owner, error) {
	bucket, err := m.CanonicalSiteBucket(key)
	if err != nil {
		return Owner{}, err
	}
	return m.Owners[m.Buckets[bucket]], nil
}

func (m Manifest) CanonicalSiteBucket(key string) (uint16, error) {
	if key == "" || strings.TrimSpace(key) != key || strings.ContainsAny(key, "/\x00\n\r") || strings.ToLower(key) != key {
		return 0, errors.New("captured canonical site key required")
	}
	hash := sha256.Sum256([]byte("site\x00" + key))
	return uint16(binary.BigEndian.Uint64(hash[:8]) % VirtualBuckets), nil
}
func (m Manifest) route(key string) Owner {
	hash := sha256.Sum256([]byte(key))
	bucket := binary.BigEndian.Uint64(hash[:8]) % VirtualBuckets
	return m.Owners[m.Buckets[bucket]]
}

func WriteManifest(root string, m Manifest) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeManifestBytes(root, raw)
}

func writeManifestBytes(root string, raw []byte) error {
	f, err := os.CreateTemp(root, ".manifest-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = f.Chmod(0600); err != nil {
		return err
	}
	if _, err = f.Write(raw); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(root, "manifest.json")); err != nil {
		return err
	}
	d, err := os.Open(root)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// SetImportedIDCeiling is used only before creating an offline migration target.
// All future bucket ranges lie strictly above every captured identity, including
// IDs created after a previous native activation and state-preserving downgrade.
func (m *Manifest) SetImportedIDCeiling(max uint64) error {
	if max >= m.AllocationBase {
		if max >= math.MaxInt64 {
			return errors.New("captured identity space exhausted")
		}
		before := m.AllocationBase
		m.AllocationBase = max + 1
		if err := m.Validate(); err != nil {
			m.AllocationBase = before
			return err
		}
	}
	return nil
}

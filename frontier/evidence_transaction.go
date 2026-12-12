package frontier

import (
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

// EvidenceTransaction is the detector's storage boundary inside a frontier
// resource. It is not a worker/message/queue interface, and custom frontier
// resources do not have to implement it. An implementation owns its transaction,
// protection fences, receipts and acknowledgment; analyzer calls cannot commit.
type EvidenceTransaction interface {
	Read(string, interface{}) error
	Write(string, interface{}) error
	Delete([]byte) error
	Exists([]byte) error
	ReadTrapHeader(key string) (id string, signature []uint64, err error)
	WriteTrapFamily(key string, family trap.Family) error
	ReadRepeatedFamilyStatus(id string) (epoch string, supportSites int, exempt bool, err error)
	ReadRepeatedCandidate(id string, requireFull bool) (family repetition.FamilyState, complete bool, err error)
	Increment(string, int64) error
	AllocateSourceID(uri, site string) (int64, error)
	StructureCandidates(namespace string, signature []uint64) (map[string]bool, error)
	IndexStructure(namespace, id string, signature []uint64) error
	InvalidateStructure(namespace string)
	MarkRouting() error
	Project(repetition.Update) error
}

// Retain the legacy missing-record identity for existing callers while allowing
// native adapters to translate their engine's not-found result at this boundary.
var ErrEvidenceMissing = badger.ErrKeyNotFound

type badgerEvidenceTransaction struct {
	store  *Store
	tx     *badger.Txn
	caches []*structureLookupCache
}

func (s *Store) detectorTransaction(tx *badger.Txn, caches ...*structureLookupCache) *badgerEvidenceTransaction {
	return &badgerEvidenceTransaction{store: s, tx: tx, caches: caches}
}
func (t *badgerEvidenceTransaction) Read(key string, out interface{}) error {
	return read(t.tx, key, out)
}
func (t *badgerEvidenceTransaction) Write(key string, value interface{}) error {
	return write(t.tx, key, value)
}
func (t *badgerEvidenceTransaction) Delete(key []byte) error { return t.tx.Delete(key) }
func (t *badgerEvidenceTransaction) Exists(key []byte) error { _, err := t.tx.Get(key); return err }
func (t *badgerEvidenceTransaction) ReadTrapHeader(key string) (string, []uint64, error) {
	var h trapFamilyHeader
	err := readTrapFamilyHeader(t.tx, key, &h)
	return h.ID, h.Signature, err
}
func (t *badgerEvidenceTransaction) WriteTrapFamily(key string, family trap.Family) error {
	return t.store.writeTrapFamily(t.tx, key, family)
}
func (t *badgerEvidenceTransaction) ReadRepeatedFamilyStatus(id string) (string, int, bool, error) {
	var f struct {
		Epoch        string `json:"epoch"`
		SupportSites int    `json:"support_sites"`
		Exempt       bool   `json:"exempt"`
	}
	err := read(t.tx, "repeated/family/"+id, &f)
	return f.Epoch, f.SupportSites, f.Exempt, err
}
func (t *badgerEvidenceTransaction) ReadRepeatedCandidate(id string, _ bool) (family repetition.FamilyState, complete bool, err error) {
	err = read(t.tx, "repeated/family/"+id, &family)
	return family, true, err
}
func (t *badgerEvidenceTransaction) Increment(key string, n int64) error {
	return increment(t.tx, key, n)
}
func (t *badgerEvidenceTransaction) AllocateSourceID(_ string, _ string) (id int64, err error) {
	if err = increment(t.tx, "repeated/source_sequence", 1); err == nil {
		err = read(t.tx, "repeated/source_sequence", &id)
	}
	return
}
func (t *badgerEvidenceTransaction) StructureCandidates(namespace string, signature []uint64) (map[string]bool, error) {
	return cachedStructureCandidates(t.tx, namespace, signature, t.caches...)
}
func (t *badgerEvidenceTransaction) IndexStructure(namespace, id string, signature []uint64) error {
	return indexStructure(t.tx, namespace, id, signature)
}
func (t *badgerEvidenceTransaction) InvalidateStructure(namespace string) {
	invalidateStructureCandidates(namespace, t.caches...)
}
func (t *badgerEvidenceTransaction) MarkRouting() error { return t.store.markRepeatedRouting(t.tx) }
func (t *badgerEvidenceTransaction) Project(update repetition.Update) error {
	return t.store.enqueueRepeatedProjection(t.tx, update)
}

func optionalEvidenceRead(t EvidenceTransaction, key string, out interface{}) error {
	err := t.Read(key, out)
	if err == ErrEvidenceMissing {
		return nil
	}
	return err
}

// PreparedTrapUpdate stages one selected family's effects inside the caller's
// existing transaction. It must not flush storage or acknowledge a delivery.
// Native resources can retain immutable vector references instead of decoding
// every other site's fingerprints; the legacy path keeps its full record.
type PreparedTrapUpdate struct {
	FreshLinks, Redundancy, Novelty float64
	Qualified                       map[string]int
	Eligible                        map[string]bool
	Stage                           func() error
}
type TrapUpdatePreparer interface {
	PrepareTrapUpdate(initial trap.Family, observation trap.Observation, settings trap.Settings) (PreparedTrapUpdate, error)
}

// HostRouting is a compact projection of the existing retained observation
// window. It contains no observations, URLs, text or additional fingerprints.
type HostRouting struct {
	Format int               `json:"format"`
	Epoch  string            `json:"epoch"`
	Hosts  map[string]string `json:"hosts"`
}
type HostRoutingReader interface {
	ReadRepeatedHostRouting(canonical, hostname string) (family, epoch string, available bool, err error)
}
type HostRoutingWriter interface {
	StageRepeatedHostRouting(canonical string, routing HostRouting) error
}

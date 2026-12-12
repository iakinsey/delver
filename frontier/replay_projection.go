package frontier

import "errors"

// ProtectReplayPrimary applies the same projection used by the owner export to
// an already captured metadata record. A blocked destination is omitted; blocked
// source/scope references are cleared without discarding an eligible destination.
// IDs, generations, ordering metadata and traversal paths remain unchanged.
func ProtectReplayPrimary(record ReplayPrimaryRecord, match func(string) bool) (ReplayPrimaryRecord, bool, error) {
	if match == nil {
		return record, false, errors.New("current protection predicate required")
	}
	if match(record.Candidate.Request.URI) {
		return record, false, nil
	}
	if clearProtectedRequestReferences(&record.Candidate.Request, match) {
		record.Candidate.NormalPinned = true
		record.Candidate.Repeated = false
	}
	return record, true, nil
}

package frontiercodec

import (
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/trap"
)

// Pure compact event preparation, shared with native owner transactions. No
// catalog, owner lock, database or acknowledgment is created by this codec.
func prepareTrapLogAdvance(key string, previous familyHeader, initial trap.Family, o trap.Observation, settings trap.Settings) (PreparedTrapAdvance, trap.Family, error) {
	var empty PreparedTrapAdvance
	if err := settings.Validate(); err != nil {
		return empty, trap.Family{}, err
	}
	if key != "trap/family/"+initial.ID || len(initial.Signature) != 64 {
		return empty, trap.Family{}, errors.New("compact trap identity mismatch")
	}
	sequence := uint64(1)
	if previous.TrapLog != nil {
		if previous.TrapLog.ID != initial.ID || !equalU64(previous.TrapLog.Signature, initial.Signature) || previous.TrapLog.Retired > previous.TrapLog.Checkpoint || previous.TrapLog.Checkpoint > previous.TrapLog.Sequence {
			return empty, trap.Family{}, errors.New("compact trap header identity mismatch")
		}
		sequence = previous.TrapLog.Sequence + 1
		if sequence == 0 {
			return empty, trap.Family{}, errors.New("trap log sequence exhausted")
		}
	}
	advance := trap.AdvanceFamily(trapFamilyNext(initial, o.Site), o, &settings)
	event, err := json.Marshal(trapLogEvent{1, sequence, o, settings})
	if err != nil {
		return empty, trap.Family{}, err
	}
	digest := familyHash(append([]byte(previous.Digest), event...))
	log := &trapLogHeader{Version: 1, Sequence: sequence, ID: initial.ID, Signature: append([]uint64(nil), initial.Signature...)}
	var checkpoint []byte
	if previous.TrapLog == nil {
		log.Checkpoint = sequence
		log.CheckpointDigest = digest
		checkpoint, err = json.Marshal(trapLogCheckpoint{1, sequence, advance.Family})
	} else {
		log.Checkpoint = previous.TrapLog.Checkpoint
		log.CheckpointDigest = previous.TrapLog.CheckpointDigest
		if sequence-log.Checkpoint >= uint64(settings.FamilyWindow) {
			log.Checkpoint = sequence
			log.CheckpointDigest = digest
			checkpoint, err = json.Marshal(trapLogCheckpoint{1, sequence, advance.Family})
		}
	}
	if err != nil {
		return empty, trap.Family{}, err
	}
	// A committed checkpoint owns all earlier observations. Retire at most eight
	// obsolete event keys in this same transaction, without reading history or
	// scheduling another maintenance scan. Existing headers start at zero and
	// catch up incrementally. Delivery receipts and pending decisions are separate
	// obligations and must not be removed with replay input.
	if previous.TrapLog != nil {
		log.Retired = previous.TrapLog.Retired
	}
	retireThrough := log.Retired + min(uint64(8), min(log.Checkpoint, sequence-1)-log.Retired)
	retireFrom := log.Retired
	log.Retired = retireThrough
	header := familyHeader{Digest: digest, TrapLog: log}
	raw, err := json.Marshal(header)
	if err != nil {
		return empty, trap.Family{}, err
	}
	rows := []Mutation{{Record: Record{Key: trapLogEventKey(key, sequence), Value: event}}, {Record: Record{Key: []byte(familyPrefix(key) + "head"), Value: raw}}}
	if checkpoint != nil {
		rows = append(rows, Mutation{Record: Record{Key: trapLogKey(key, "checkpoint"), Value: checkpoint}})
	}
	for retired := retireFrom; retired < retireThrough; {
		retired++
		rows = append(rows, Mutation{Record: Record{Key: trapLogEventKey(key, retired)}, Delete: true})
	}
	return PreparedTrapAdvance{PreviousDigest: previous.Digest, Digest: digest, FreshLinks: advance.FreshLinks, Redundancy: advance.Redundancy, Novelty: advance.Novelty, Qualified: advance.Qualified, Eligible: advance.Eligible, key: key, header: header, logWrites: rows}, advance.Family, nil
}

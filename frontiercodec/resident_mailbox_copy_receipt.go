package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iakinsey/delver/protection"
)

func residentCopiedKey(bucket uint16, receipt string, position uint8) []byte {
	return []byte(fmt.Sprintf("resident/mailbox/copied/%04x/%s/%03d", bucket, familyHash([]byte(receipt)), position))
}
func residentCopyCoreDigest(event StagedEvent) [32]byte {
	event.Source = IdentityRef{}
	event.Scope = IdentityRef{}
	event.Request.Origin = ""
	event.Request.ScopeRoot = ""
	event.SourceEvidenceID = 0
	event.SourceRepeated = false
	raw, _ := json.Marshal(event)
	return sha256.Sum256(raw)
}

// The source job is the original durable envelope. Its position/target/traversal
// identity cannot change, but cleanup may sanitize source/scope associations.
// Already transferred positions need no second copy after such sanitization.
func (m *ResidentMailbox) copiedSourcePosition(ctx context.Context, bucket uint16, receipt string, event StagedEvent) (bool, error) {
	if err := validateResidentOwner(m.engine); err != nil {
		return false, err
	}
	raw, err := m.engine.Get(ctx, residentCopiedKey(bucket, receipt, event.Position))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	encoded, _ := json.Marshal(event)
	full := sha256.Sum256(encoded)
	if len(raw) == 32 {
		if bytes.Equal(raw, full[:]) {
			return true, nil
		}
		return false, protection.ErrChanged // legacy receipt needs verified upgrade
	}
	if len(raw) != 72 {
		return false, errors.New("invalid copied-position receipt")
	}
	core := residentCopyCoreDigest(event)
	if readResidentSequence(raw[32:40]) != uint64(event.Target.ID) || !bytes.Equal(raw[40:], core[:]) {
		return false, errors.New("source position changed its target or traversal metadata")
	}
	return true, nil
}

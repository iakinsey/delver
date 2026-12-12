package trap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// FamilyID is the existing structural-family identity; hostnames are excluded.
func FamilyID(signature []uint64) string {
	raw, _ := json.Marshal(signature)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

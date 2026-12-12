package repetition

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/iakinsey/delver/trap"
)

// SettingsEpoch identifies compatible retained observations. Scheduling mode
// and admission share do not change the observations or family measurements.
func SettingsEpoch(settings Settings) string {
	settings.Mode = ""
	settings.AdmissionShare = 0
	raw, _ := json.Marshal(struct {
		Version  int
		Settings Settings
	}{ProfileVersion, settings})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// ProfileFamilyID is independent of a hostname and physical shard placement.
// Similar (rather than identical) profiles are selected through bounded lookup
// and must still pass Compare before an owner accepts their observation.
func ProfileFamilyID(p Profile) string {
	raw, _ := json.Marshal(struct {
		Structure, Text trap.HashVector
		Destinations    DestinationVector
	}{p.Structure, p.Text, p.Destinations})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

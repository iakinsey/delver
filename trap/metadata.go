package trap

import "strings"

// IsMetadataKey identifies the versioned expanded detector state shared by
// owner-controlled export, reverse projection, and replay.
func IsMetadataKey(key string) bool {
	for _, prefix := range []string{"trap/pattern/", "trap/pattern-hold/", "trap/survey/", "trap/survey-delivery/", "trap/survey-hold/", "native/trap-owner-receipt/pattern/"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// Metadata schemas are shared by native owners and administrative state
// projection. Worker and queue messages do not depend on these records.
type PatternHold struct {
	Epoch   string `json:"epoch,omitempty"`
	Survey  bool   `json:"survey,omitempty"`
	Site    string `json:"site"`
	Origin  string `json:"origin"`
	Pattern string `json:"pattern"`
}

type SurveyScope struct {
	Budget       SurveyBudget   `json:"budget"`
	Members      []string       `json:"members,omitempty"`
	MemberCounts map[string]int `json:"member_counts,omitempty"`
}

type SurveyDelivery struct {
	Settings  SurveySettings `json:"settings,omitempty"`
	Epoch     string         `json:"epoch"`
	ID        string         `json:"id"`
	URI       string         `json:"uri"`
	Family    string         `json:"family,omitempty"`
	Pattern   string         `json:"pattern"`
	Completed bool           `json:"completed"`
}

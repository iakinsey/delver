package protection

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestCapturedRuleSnapshotPreservesDigestAndAssessments(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(map[bool]string{false: "null", true: "empty"}[empty], func(t *testing.T) {
			var phrases []string
			if empty {
				phrases = []string{}
			}
			rules := []Rule{{ID: "disabled", Enabled: false, Phrases: phrases}, {ID: "context", Enabled: true, Mode: "context", Version: 2, Phrases: phrases, WindowTokens: 32, Groups: [][]string{{"junior"}, {"violet"}, {"parcel"}}}}
			live := &Policy{state: State{RulesVersion: 2, Rules: rules}}
			live.reindexLocked()
			digest := live.RulesDigest()
			for name, state := range map[string]State{"configuration": live.Configuration(), "snapshot": live.Snapshot(), "public": live.PublicSnapshot()} {
				require.Equal(t, phrases == nil, state.Rules[0].Phrases == nil, name)
				replayed, e := AssessmentSnapshot(state.RulesVersion, state.Rules)
				require.NoError(t, e, name)
				require.Equal(t, digest, replayed.RulesDigest(), name)
			}
			raw, e := json.Marshal(live.Configuration())
			require.NoError(t, e)
			var captured State
			require.NoError(t, json.Unmarshal(raw, &captured))
			require.Equal(t, phrases == nil, captured.Rules[0].Phrases == nil)
			snapshot, e := AssessmentSnapshot(captured.RulesVersion, captured.Rules)
			require.NoError(t, e)
			require.Equal(t, digest, snapshot.RulesDigest())
			for _, text := range []string{"ordinary synthetic material", "junior violet parcel"} {
				require.Equal(t, live.Assess("http://fixture.invalid/", []byte(text), ""), snapshot.Assess("http://fixture.invalid/", []byte(text), ""))
				assessment, e := live.PrepareAssessment("http://fixture.invalid/", []byte(text), "", true)
				require.NoError(t, e)
				_, e = snapshot.ReplayAssessment("http://fixture.invalid/", assessment)
				require.NoError(t, e)
			}
			require.Equal(t, digest, live.RulesDigest())
			captured.Rules[1].Groups[0][0] = "changed"
			require.Equal(t, "junior", live.state.Rules[1].Groups[0][0], "snapshot must remain a deep copy")
		})
	}
}

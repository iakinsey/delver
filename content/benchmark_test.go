package content

import (
	"encoding/json"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"testing"
)

// Measures the defensive checks repeated at durable queues and sink boundaries.
func BenchmarkPreparedContentBoundary(b *testing.B) {
	policy, err := protection.AssessmentSnapshot(1, []protection.Rule{{ID: "fixture", Enabled: true, Phrases: []string{"harmless synthetic indicator"}}})
	if err != nil {
		b.Fatal(err)
	}
	c, err := Prepare(fixture(), "delivery", repetition.Default(), policy, false)
	if err != nil {
		b.Fatal(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		b.Fatal(err)
	}
	m := types.Message{ID: "delivery", MessageType: types.CompositeAnalysisType, Message: raw}
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err = Message(m, repetition.Default(), policy, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPreparedAssessmentEnforcement(b *testing.B) {
	policy, err := protection.AssessmentSnapshot(1, nil)
	if err != nil {
		b.Fatal(err)
	}
	c, err := Prepare(fixture(), "delivery", repetition.Default(), policy, false)
	if err != nil {
		b.Fatal(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		b.Fatal(err)
	}
	m := types.Message{MessageType: types.CompositeAnalysisType, Message: raw}
	b.Run("full_record", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var c message.CompositeAnalysis
			if err := Decode(raw, &c); err != nil {
				b.Fatal(err)
			}
			if err := Enforce(c, policy, "crawl", "run", 0); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("assessment_only", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := EnforceMessage(m, policy, "crawl", "run", 0); err != nil {
				b.Fatal(err)
			}
		}
	})
}

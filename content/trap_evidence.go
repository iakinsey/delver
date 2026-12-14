package content

import (
	"crypto/sha256"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// TrapEvidence is shared by live extraction and stored analysis. Compatible
// bounded sketches and an assessed text digest can be used without plaintext.
// No missing observation causes a fetch.
func TrapEvidence(c message.CompositeAnalysis) (trap.PageEvidence, error) {
	uri := c.EffectiveURI
	if uri == "" {
		uri = c.URI
	}
	if c.AnalysisEvidence != nil && len(c.AnalysisEvidence.Traps) > 0 {
		var p trap.PageEvidence
		if c.AnalysisEvidence.Version != 2 {
			return p, fmt.Errorf("trap evidence requires analysis version 2")
		}
		if e := strictEvidence(c.AnalysisEvidence.Traps, &p); e != nil {
			return p, e
		}
		if p.URI != uri {
			return p, fmt.Errorf("trap evidence response location mismatch")
		}
		return p, p.Validate()
	}
	var fingerprint trap.HashVector
	digest := ""
	coverage := "content_unavailable"
	if c.AnalysisEvidence != nil {
		var stored repetition.StoredProfile
		if strictEvidence(c.AnalysisEvidence.Repeated, &stored) == nil && stored.Version == repetition.ProfileVersion && stored.Profile.URI == uri && stored.Reason == "" {
			fingerprint = stored.Profile.Text
			coverage = "available"
		}
		var assessment protection.StoredAssessment
		if strictEvidence(c.AnalysisEvidence.Protection, &assessment) == nil && assessment.Version == protection.AssessmentVersion && assessment.URI == uri && assessment.TextAvailable && len(assessment.TextSHA256) == 64 && assessment.TextSHA256 != trap.Digest("") {
			digest = assessment.TextSHA256
			if len(fingerprint) == 0 {
				coverage = "exact_content_only"
			}
		}
	}
	if text, ok := c.Features[features.TextField].(string); ok {
		if len(text) > 256<<10 {
			fingerprint = nil
			digest = ""
			coverage = "text_limit"
		} else {
			digest = fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
			if len(fingerprint) == 0 {
				fingerprint, coverage = repetition.TextFingerprint(text, 256)
				if coverage == "" {
					coverage = "available"
				}
			}
			if len(fingerprint) == 0 {
				digest = ""
			}
		}
	}
	var links features.URIs
	c.LoadPermissive(features.UrlField, &links)
	p, e := trap.BuildPageEvidence(uri, c.Origin, digest, fingerprint, links, len(fingerprint) > 0 || digest != "")
	if e != nil {
		return p, e
	}
	if p.Coverage != "outgoing_limit" {
		p.Coverage = coverage
	}
	var a features.Adversarial
	if c.LoadPermissive(features.AdversarialField, &a) && a.Structure != nil && a.Structure.URI == uri && len(a.Structure.Signature) == 64 {
		p.Family = trap.FamilyID(a.Structure.Signature)
	}
	return p, p.Validate()
}

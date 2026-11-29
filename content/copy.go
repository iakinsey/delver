package content

import (
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

// CopySpec is an operator-captured, metadata-only description of an offline
// project copy. OwnerSource identifies its original run-owned source path.
type CopySpec struct {
	ID            string              `json:"id"`
	Host          string              `json:"host"`
	CrawlID       string              `json:"crawl_id"`
	RunID         string              `json:"run_id"`
	Configuration string              `json:"configuration"`
	OwnerSource   string              `json:"owner_source"`
	RulesDigest   string              `json:"rules_digest"`
	RulesVersion  int                 `json:"rules_version"`
	Rules         []protection.Rule   `json:"rules"`
	Repeated      repetition.Settings `json:"repeated"`
	BodyOutputs   []string            `json:"body_outputs"`
}
type CopyProof struct {
	FrontierRebuildRequired bool   `json:"frontier_rebuild_required,omitempty"`
	ID                      string `json:"id"`
	Host                    string `json:"host"`
	Path                    string `json:"path"`
	Format                  string `json:"format"`
	CrawlID                 string `json:"crawl_id"`
	RunID                   string `json:"run_id"`
	Configuration           string `json:"configuration"`
	Before                  string `json:"before"`
	After                   string `json:"after"`
	Compared                int64  `json:"compared"`
	Unavailable             int64  `json:"unavailable"`
	Unknown                 int64  `json:"unknown"`
	TextOutputs             int64  `json:"text_outputs"`
	NgramOutputs            int64  `json:"ngram_outputs"`
	ParityPassed            bool   `json:"parity_passed"`
	Verified                bool   `json:"verified"`
}

// CopyGate is the complete, operator-collected preparation result. Removal of
// an offline copy requires the current run gate and every listed copy gate.
type CopyGate struct {
	RecordParityComplete bool        `json:"record_parity_complete"`
	CrawlID              string      `json:"crawl_id"`
	RunID                string      `json:"run_id"`
	Configuration        string      `json:"configuration"`
	ShadowComplete       bool        `json:"shadow_complete"`
	Baseline             string      `json:"baseline_analysis_sha256"`
	Evidence             string      `json:"evidence_analysis_sha256"`
	Copies               []CopyProof `json:"copies"`
}

package recovery

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type textCopyProgress struct {
	Spec  string            `json:"spec"`
	Proof content.CopyProof `json:"proof"`
}

func textCopyJob(spec content.CopySpec, before string) string {
	raw, _ := json.Marshal([]string{spec.Configuration, spec.ID, before})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func copyScope(spec content.CopySpec, path, format string) (*protection.Policy, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) == string(os.PathSeparator) || spec.ID == "" || spec.Host == "" || spec.CrawlID == "" || spec.RunID == "" || len(spec.Configuration) != 64 || !filepath.IsAbs(spec.OwnerSource) {
		return nil, fmt.Errorf("copy identity, original ownership path, run and configuration required")
	}
	if format == "jsonl" || format == "tar" || format == "frontier" || format == "directory" {
		scope := filepath.Join("crawls", spec.CrawlID, "runs", spec.RunID)
		if !strings.Contains(filepath.Clean(spec.OwnerSource), scope) {
			return nil, fmt.Errorf("analysis copy ownership must identify the selected crawl and run")
		}
	}
	if e := spec.Repeated.Validate(); e != nil {
		return nil, e
	}
	if e := content.ValidateBodyOutputs(spec.BodyOutputs); e != nil {
		return nil, e
	}
	p, e := protection.AssessmentSnapshot(spec.RulesVersion, spec.Rules)
	if e != nil {
		return nil, e
	}
	if p.RulesDigest() != spec.RulesDigest {
		return nil, fmt.Errorf("captured protection rule digest mismatch")
	}
	return p, nil
}
func readTextCopyMetadata(ctx context.Context, path string, fields []string) error {
	info, e := os.Lstat(path)
	if e != nil {
		return e
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported metadata copy")
	}
	file, e := os.Open(path)
	if e != nil {
		return e
	}
	var header [16]byte
	size, readErr := file.Read(header[:])
	file.Close()
	if readErr != nil && readErr != io.EOF {
		return readErr
	}
	if bytes.Equal(header[:size], []byte("SQLite format 3\x00")) {
		return inspectTextSQLite(ctx, path, fields)
	}
	if info.Size() > 128<<20 {
		return fmt.Errorf("metadata copy exceeds inspection bound")
	}
	raw, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	if len(raw) == 0 && (strings.HasSuffix(path, ".sqlite-wal") || strings.HasSuffix(path, ".sqlite-shm")) {
		return nil
	}
	if strings.HasSuffix(path, ".sqlite-shm") && len(raw)%32768 == 0 {
		return nil
	}
	return inspectTextMetadata(raw, fields)
}

// Legacy analysis exports store CompositeAnalysis directly rather than a Message.
// Wrap only for comparison; rewrite retains the original external record shape.
func copyAnalysisEnvelope(raw []byte) ([]byte, bool, bool, error) {
	var fields map[string]json.RawMessage
	if e := content.Decode(raw, &fields); e != nil {
		return nil, false, false, e
	}
	if _, ok := fields["message_type"]; ok {
		return raw, false, true, nil
	}
	if _, ok := fields["features"]; !ok {
		return raw, false, false, nil
	}
	var analysis message.CompositeAnalysis
	if e := content.Decode(raw, &analysis); e != nil {
		return nil, false, false, e
	}
	if analysis.URI == "" {
		return nil, false, false, fmt.Errorf("unidentified legacy analysis record")
	}
	id := string(analysis.RequestID)
	if analysis.AnalysisEvidence != nil && analysis.AnalysisEvidence.DeliveryID != "" {
		id = analysis.AnalysisEvidence.DeliveryID
	}
	if id == "" {
		id = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	encoded, e := json.Marshal(types.Message{ID: id, MessageType: types.CompositeAnalysisType, Message: json.RawMessage(bytes.TrimSpace(raw))})
	return encoded, true, true, e
}

func prepareCopyJSONL(ctx context.Context, path, source, job string, ledger *report.Store, spec content.CopySpec, p *protection.Policy, proof *content.CopyProof) error {
	f, e := history.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 64<<10)
	var offset int64
	batch := []report.ContentReceipt{}
	commit := func() error {
		if len(batch) == 0 {
			return nil
		}
		e := ledger.CommitContentRetention(ctx, job, textCopyProgress{Proof: *proof, Spec: copySpecDigest(spec)}, batch)
		batch = nil
		return e
	}
	for {
		if e = ctx.Err(); e != nil {
			return e
		}
		raw, readErr := history.ReadLine(reader)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if len(raw) > 0 {
			if raw[len(raw)-1] != '\n' {
				return fmt.Errorf("uncommitted offline history tail prevents comparison")
			}
			analysisRaw, _, isMessage, wrapErr := copyAnalysisEnvelope(raw)
			if wrapErr != nil {
				return wrapErr
			}
			if !isMessage {
				if e = inspectTextMetadata(raw, spec.BodyOutputs); e != nil {
					return e
				}
			} else {
				previous, e := ledger.ContentRetentionReceipt(ctx, job, source, offset)
				var compared content.Comparison
				if e == nil && previous.InputSHA256 == fmt.Sprintf("%x", sha256.Sum256(analysisRaw)) {
					compared = previous
				} else {
					if e != nil && !errors.Is(e, sql.ErrNoRows) {
						return e
					}
					compared, e = content.Compare(analysisRaw, spec.Repeated, p, spec.BodyOutputs...)
					if e != nil {
						return e
					}
				}
				var assessment protection.StoredAssessment
				if e = json.Unmarshal(compared.Evidence.Protection, &assessment); e != nil {
					return e
				}
				_, compatibilityErr := p.ReplayAssessment(assessment.URI, compared.Evidence.Protection)
				if compatibilityErr != nil && !errors.Is(compatibilityErr, protection.ErrEvidenceUnavailable) {
					return compatibilityErr
				}
				if compatibilityErr == nil && assessment.Assessment.Disposition == "block" {
					return fmt.Errorf("restricted indicator in offline copy requires workspace quarantine and copy sanitization")
				}
				proof.Compared++
				if !compared.BodyAvailable {
					proof.Unavailable++
				}
				proof.TextOutputs += int64(compared.TextOutputs)
				proof.NgramOutputs += int64(compared.NgramOutputs)
				batch = append(batch, report.ContentReceipt{Source: source, Position: offset, Proof: compared})
			}
			offset += int64(len(raw))
		}
		if len(batch) >= 128 {
			if e = commit(); e != nil {
				return e
			}
		}
		if readErr == io.EOF {
			return commit()
		}
	}
}
func copySpecDigest(spec content.CopySpec) string {
	raw, _ := json.Marshal(spec)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
func inspectCopyTree(ctx context.Context, root, sourceRoot, job string, ledger *report.Store, spec content.CopySpec, p *protection.Policy, proof *content.CopyProof) error {
	managed := map[string]bool{}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if path == root {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink in text-copy inventory")
		}
		relative, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		if managed[path] {
			return nil
		}
		if d.IsDir() {
			if _, e = os.Stat(filepath.Join(path, "MANIFEST")); e == nil {
				if filepath.Base(path) != "frontier" {
					return fmt.Errorf("unknown database in text-copy inventory")
				}
				obsolete, auditErr := inspectTextFrontier(ctx, path, spec.BodyOutputs)
				if auditErr != nil {
					return auditErr
				}
				proof.FrontierRebuildRequired = proof.FrontierRebuildRequired || obsolete
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".jsonl") {
			if e = prepareCopyJSONL(ctx, path, sourceRoot+"!/"+relative, job, ledger, spec, p, proof); e != nil {
				return e
			}
			if files, e := history.ManagedFiles(path); e != nil {
				return e
			} else {
				for _, file := range files {
					managed[file] = true
				}
			}
			return nil
		}
		return readTextCopyMetadata(ctx, path, spec.BodyOutputs)
	})
}
func inspectCopy(ctx context.Context, path, format, job string, ledger *report.Store, spec content.CopySpec, p *protection.Policy, proof *content.CopyProof) error {
	switch format {
	case "jsonl":
		if history.Segmented(path) {
			return fmt.Errorf("archive all compressed history members together before offline copy processing")
		}
		return prepareCopyJSONL(ctx, path, path, job, ledger, spec, p, proof)
	case "frontier":
		obsolete, auditErr := inspectTextFrontier(ctx, path, spec.BodyOutputs)
		proof.FrontierRebuildRequired = proof.FrontierRebuildRequired || obsolete
		return auditErr
	case "metadata":
		return readTextCopyMetadata(ctx, path, spec.BodyOutputs)
	case "report-sqlite":
		return inspectTextSQLite(ctx, path, spec.BodyOutputs)
	case "directory":
		return inspectCopyTree(ctx, path, path, job, ledger, spec, p, proof)
	case "sqlite-gzip":
		scratch, e := os.MkdirTemp(filepath.Dir(path), ".delver-recovery-")
		if e != nil {
			return e
		}
		defer os.RemoveAll(scratch)
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		defer f.Close()
		z, e := gzip.NewReader(f)
		if e != nil {
			return e
		}
		defer z.Close()
		target := filepath.Join(scratch, "report.sqlite")
		out, e := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		_, e = io.Copy(out, &contextReader{ctx: ctx, source: z})
		ce := out.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
		return inspectTextSQLite(ctx, target, spec.BodyOutputs)
	case "tar":
		scratch, e := os.MkdirTemp(filepath.Dir(path), ".delver-recovery-")
		if e != nil {
			return e
		}
		defer os.RemoveAll(scratch)
		if _, e = unpack(ctx, path, scratch); e != nil {
			return e
		}
		return inspectCopyTree(ctx, scratch, path, job, ledger, spec, p, proof)
	default:
		return fmt.Errorf("unsupported text-copy format")
	}
}
func PrepareTextCopy(ctx context.Context, path, format, evidence string, spec content.CopySpec) (result content.CopyProof, err error) {
	result = content.CopyProof{ID: spec.ID, Host: spec.Host, Path: path, Format: format, CrawlID: spec.CrawlID, RunID: spec.RunID, Configuration: spec.Configuration, Unknown: 1}
	p, e := copyScope(spec, path, format)
	if e != nil {
		return result, e
	}
	result.Before, e = FingerprintContext(ctx, path)
	if e != nil {
		return result, e
	}
	ledger, e := report.Open(evidence, false)
	if e != nil {
		return result, e
	}
	defer ledger.Close()
	if e = ledger.EnsureContentRetention(ctx); e != nil {
		return result, e
	}
	job := textCopyJob(spec, result.Before)
	if raw, e := ledger.LoadContentRetention(ctx, job); e == nil {
		var old textCopyProgress
		if e = json.Unmarshal(raw, &old); e != nil {
			return result, e
		}
		if old.Spec != copySpecDigest(spec) {
			return result, fmt.Errorf("copy preparation settings changed")
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return result, e
	}
	if e = inspectCopy(ctx, path, format, job, ledger, spec, p, &result); e != nil {
		return result, e
	}
	after, e := FingerprintContext(ctx, path)
	if e != nil {
		return result, e
	}
	if after != result.Before {
		return result, fmt.Errorf("offline copy changed during comparison")
	}
	result.Unknown = 0
	result.ParityPassed = true
	if result.TextOutputs == 0 && result.NgramOutputs == 0 && !result.FrontierRebuildRequired {
		result.After = result.Before
		result.Verified = true
		result.FrontierRebuildRequired = false
	}
	if e = ledger.CommitContentRetention(ctx, job, textCopyProgress{Spec: copySpecDigest(spec), Proof: result}, nil); e != nil {
		return result, e
	}
	return result, nil
}

type copyReceiptReader struct {
	ctx         context.Context
	ledger      *report.Store
	job, source string
	after       int64
	batch       []report.ContentReceipt
}

func (r *copyReceiptReader) next() (content.Comparison, error) {
	if len(r.batch) == 0 {
		batch, e := r.ledger.ContentReceiptPage(r.ctx, r.job, r.source, r.after)
		if e != nil {
			return content.Comparison{}, e
		}
		if len(batch) == 0 {
			return content.Comparison{}, io.EOF
		}
		r.batch = batch
	}
	item := r.batch[0]
	r.batch = r.batch[1:]
	r.after = item.Position
	return item.Proof, nil
}
func rewriteCopyJSONL(ctx context.Context, path, source, job string, ledger *report.Store, spec content.CopySpec, p *protection.Policy) error {
	reader := copyReceiptReader{ctx: ctx, ledger: ledger, job: job, source: source, after: -1}
	return history.Rewrite(ctx, path, func(raw []byte) ([]byte, bool, error) {
		analysisRaw, direct, analysis, wrapErr := copyAnalysisEnvelope(raw)
		if wrapErr != nil {
			return nil, false, wrapErr
		}
		if !analysis {
			return raw, false, inspectTextMetadata(raw, spec.BodyOutputs)
		}
		proof, e := reader.next()
		if e != nil {
			return nil, false, fmt.Errorf("copy has an unprepared record")
		}
		clean, e := content.RemoveVerified(analysisRaw, proof, spec.Repeated, p, spec.BodyOutputs...)
		if e == nil && direct {
			var envelope types.Message
			if e = content.Decode(clean, &envelope); e == nil {
				clean = append(envelope.Message, '\n')
			}
		}
		return clean, true, e
	}, func() error {
		_, e := reader.next()
		if e != io.EOF {
			if e != nil {
				return e
			}
			return fmt.Errorf("copy is missing a prepared record")
		}
		return nil
	})
}
func removeCopyTree(ctx context.Context, root, source, job string, ledger *report.Store, spec content.CopySpec, p *protection.Policy) error {
	managed := map[string]bool{}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if path == root {
			return nil
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if managed[path] {
			return nil
		}
		if d.IsDir() {
			if _, e = os.Stat(filepath.Join(path, "MANIFEST")); e == nil {
				if filepath.Base(path) != "frontier" {
					return fmt.Errorf("unknown database in replacement")
				}
				if e = compactTextFrontier(ctx, path); e != nil {
					return e
				}
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		relative, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		if e = rewriteCopyJSONL(ctx, path, source+"!/"+relative, job, ledger, spec, p); e != nil {
			return e
		}
		files, e := history.ManagedFiles(path)
		if e != nil {
			return e
		}
		for _, file := range files {
			managed[file] = true
		}
		return nil
	})
}
func validateCopyGate(spec content.CopySpec, prepared content.CopyProof, gate content.CopyGate) error {
	parityComplete := gate.RecordParityComplete
	if gate.ShadowComplete {
		parityComplete = gate.Baseline != "" && gate.Baseline == gate.Evidence
	}
	if gate.CrawlID != spec.CrawlID || gate.RunID != spec.RunID || gate.Configuration != spec.Configuration || !parityComplete {
		return fmt.Errorf("current-run parity gate is incomplete")
	}
	found := false
	for _, copy := range gate.Copies {
		if !copy.ParityPassed || copy.Unknown != 0 || copy.Configuration != spec.Configuration || copy.CrawlID != spec.CrawlID || copy.RunID != spec.RunID {
			return fmt.Errorf("offline copy comparison gate is incomplete")
		}
		if copy.ID == prepared.ID && copy.Before == prepared.Before && copy.Path == prepared.Path && copy.Host == prepared.Host {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("prepared copy is absent from the complete comparison inventory")
	}
	return nil
}
func RemoveTextCopy(ctx context.Context, path, format, evidence string, spec content.CopySpec, prepared content.CopyProof, gate content.CopyGate) (result content.CopyProof, err error) {
	result = prepared
	p, e := copyScope(spec, path, format)
	if e != nil {
		return result, e
	}
	if !prepared.ParityPassed || prepared.Unknown != 0 || prepared.Path != path || prepared.Format != format || prepared.Configuration != spec.Configuration || prepared.ID != spec.ID {
		return result, fmt.Errorf("matching copy preparation required")
	}
	if e = validateCopyGate(spec, prepared, gate); e != nil {
		return result, e
	}
	recovered, e := recoverPreparedCopy(ctx, path, format, spec.Configuration, "text", func() (*Result, error) { return nil, fmt.Errorf("copy configuration changed; prepare again") })
	if e != nil {
		return result, e
	}
	if recovered != nil {
		result.After = recovered.After
		result.TextOutputs = 0
		result.NgramOutputs = 0
		result.Verified = true
		result.FrontierRebuildRequired = false
		return result, nil
	}
	current, e := FingerprintContext(ctx, path)
	if e != nil {
		return result, e
	}
	if prepared.Verified && prepared.TextOutputs == 0 && prepared.NgramOutputs == 0 && !prepared.FrontierRebuildRequired {
		if current != prepared.After {
			return result, fmt.Errorf("verified copy changed")
		}
		return result, nil
	}
	if current != prepared.Before {
		return result, fmt.Errorf("copy changed since comparison")
	}
	ledger, e := report.Open(evidence, false)
	if e != nil {
		return result, e
	}
	defer ledger.Close()
	job := textCopyJob(spec, prepared.Before)
	saved, e := ledger.LoadContentRetention(ctx, job)
	if e != nil {
		return result, e
	}
	var checkpoint textCopyProgress
	if e = json.Unmarshal(saved, &checkpoint); e != nil {
		return result, e
	}
	if checkpoint.Spec != copySpecDigest(spec) || !checkpoint.Proof.ParityPassed {
		return result, fmt.Errorf("copy preparation is unavailable")
	}
	scratch, e := os.MkdirTemp(filepath.Dir(path), ".delver-recovery-")
	if e != nil {
		return result, e
	}
	defer os.RemoveAll(scratch)
	next := filepath.Join(scratch, "replacement")
	switch format {
	case "jsonl":
		if e = copyFileContext(ctx, path, next); e != nil {
			return result, e
		}
		if e = rewriteCopyJSONL(ctx, next, path, job, ledger, spec, p); e != nil {
			return result, e
		}
	case "tar":
		tree := filepath.Join(scratch, "tree")
		if e = os.Mkdir(tree, 0700); e != nil {
			return result, e
		}
		compressed, e := unpack(ctx, path, tree)
		if e != nil {
			return result, e
		}
		if e = removeCopyTree(ctx, tree, path, job, ledger, spec, p); e != nil {
			return result, e
		}
		if e = pack(ctx, tree, next, compressed); e != nil {
			return result, e
		}
	case "frontier":
		if e = copyTree(ctx, path, next); e != nil {
			return result, e
		}
		if e = compactTextFrontier(ctx, next); e != nil {
			return result, e
		}
	case "directory":
		if e = copyTree(ctx, path, next); e != nil {
			return result, e
		}
		if e = removeCopyTree(ctx, next, path, job, ledger, spec, p); e != nil {
			return result, e
		}
	default:
		return result, fmt.Errorf("metadata copy unexpectedly contains plaintext; unsupported conversion")
	}
	// Verify the replacement's complete recognized contents before replacement.
	verified := content.CopyProof{}
	verificationDB := filepath.Join(scratch, "verification.sqlite")
	check, e := report.Open(verificationDB, false)
	if e != nil {
		return result, e
	}
	if e = check.EnsureContentRetention(ctx); e != nil {
		check.Close()
		return result, e
	}
	e = inspectCopy(ctx, next, format, "verification", check, spec, p, &verified)
	ce := check.Close()
	if e != nil {
		return result, e
	}
	if ce != nil {
		return result, ce
	}
	if verified.TextOutputs != 0 || verified.NgramOutputs != 0 || verified.FrontierRebuildRequired {
		return result, fmt.Errorf("plaintext output remains in replacement")
	}
	result.After, e = FingerprintContext(ctx, next)
	if e != nil {
		return result, e
	}
	transition := Result{Path: path, Format: format, RecoveryProof: protection.RecoveryProof{Before: prepared.Before, After: result.After, Policy: spec.Configuration}}
	if _, e = replacePreparedCopy(ctx, path, next, "text", transition); e != nil {
		return result, e
	}
	result.TextOutputs = 0
	result.NgramOutputs = 0
	result.Verified = true
	result.FrontierRebuildRequired = false
	return result, nil
}

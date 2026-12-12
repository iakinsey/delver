package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/iakinsey/delver/site"
)

func activeExportKey(record CandidateRecord) []byte {
	return append(append([]byte("native/active/"), number(uint64(record.Candidate.Sequence))...), number(uint64(record.ID))...)
}
func exportable(record CandidateRecord) bool {
	return record.Candidate.Terminal == 0 && (record.Candidate.State == "pending" || record.Candidate.State == "reserved")
}
func updateActiveIndex(ctx context.Context, b *bufferedEngine, before, after *CandidateRecord) error {
	var changes []Mutation
	if before != nil && exportable(*before) {
		changes = append(changes, Mutation{Record: Record{Key: activeExportKey(*before)}, Delete: true})
	}
	if after != nil && exportable(*after) {
		u, err := url.Parse(after.Candidate.Request.URI)
		if err != nil {
			return err
		}
		if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("active export requires a complete HTTP origin")
		}
		raw, err := json.Marshal(Head{ID: after.ID, Origin: u.Scheme + "://" + u.Host, Site: site.Key(after.Candidate.Request.URI), Order: number(uint64(after.Candidate.Sequence))})
		if err != nil {
			return err
		}
		changes = append(changes, Mutation{Record: Record{activeExportKey(*after), raw}})
	}
	return b.Commit(ctx, changes)
}

package originfrontier

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// TrapDecisions reads committed site-owner decisions, including changes not yet
// projected into the report ledger. Inspection never enters a writer mailbox.
func (q *PagedQueue) TrapDecisions(ctx context.Context) ([]frontier.TrapDecision, error) {
	out := []frontier.TrapDecision{}
	prefix := []byte("trap/blocked/")
	var after []byte
	for {
		rows, err := q.inspectEvidencePage(ctx, prefix, after)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return out, nil
		}
		for _, row := range rows {
			var decision frontier.TrapDecision
			if err := json.Unmarshal(row.Value, &decision); err != nil {
				return nil, err
			}
			if decision.Site != string(row.Key[len(prefix):]) {
				return nil, errors.New("trap decision site does not match its owner key")
			}
			if err := q.options.Policy.Check(site.HTTPURL(decision.Site)); errors.Is(err, protection.ErrBlocked) {
				continue
			} else if err != nil {
				return nil, err
			}
			out = append(out, decision)
		}
		after = rows[len(rows)-1].Key
	}
}

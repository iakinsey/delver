package originfrontier

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

// Classification and its report input become durable in the same owner commit.
// No SQLite write is added to selection or trap classification.
func (s *SpineStore) appendTrapReport(view *spineView, batch *pebble.Batch, update report.TrapUpdate) error {
	if view.Next == 0 || view.Next >= 1<<56 {
		return errors.New("trap report sequence exhausted")
	}
	raw, err := json.Marshal(update)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(raw)
	event := ReportEffect{Sequence: view.Next, Identity: fmt.Sprintf("trap-report-%x", digest), Traps: []report.TrapUpdate{update}}
	raw, err = json.Marshal(event)
	if err != nil {
		return err
	}
	if err = batch.Set(spineKey('e', view.Next), raw, nil); err != nil {
		return err
	}
	view.Next++
	return s.requirePreparedFormat(view, batch, 20)
}

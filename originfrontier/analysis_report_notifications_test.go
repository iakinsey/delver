package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeReportWakeCoalescesUntilDurableJoin(t *testing.T) {
	for _, cancelDelivery := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelDelivery), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			repeated, traps := repetition.Default(), trap.Default()
			q, err := OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &repeated, Traps: &traps}, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			if err := q.BindReportProjection(receiver); err != nil {
				t.Fatal(err)
			}
			q.reportWake = make(chan struct{}, 64)
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			var analysis message.CompositeAnalysis
			repeatedNode, trapNode := -1, -1
			for seed := uint64(0); seed < 256; seed++ {
				o := nativeTrapObservation("parallel.test", seed*100, 0)
				analysis = message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: o.URI}, Success: true, HTTPCode: 200, Timestamp: 1}, Features: map[string]interface{}{
					features.UrlField: []string{"https://destination.test/"}, features.TextField: "public documentation directory contact information resource welcome", features.AdversarialField: features.Adversarial{Structure: &o}}}
				profile, reason := repetition.Build(analysis, []string{"https://destination.test/"}, repeated)
				if reason != "" {
					t.Fatal(reason)
				}
				repeatedNode = int(q.options.Layout.Owners[RepeatedFamilyBucket(repetition.ProfileFamilyID(profile))])
				trapNode = int(q.options.Layout.Owners[TrapFamilyBucket(trap.FamilyID(o.Signature))])
				if repeatedNode != trapNode {
					break
				}
			}
			if repeatedNode == trapNode {
				t.Fatal("fixture did not find independent physical owners")
			}
			raw, err := repetition.PrepareEvidence(analysis, []string{"https://destination.test/"}, repeated)
			if err != nil {
				t.Fatal(err)
			}
			analysis.AnalysisEvidence = &message.AnalysisEvidence{Version: 1, Repeated: raw}
			delete(analysis.Features, features.TextField)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			var first atomic.Bool
			sources[repeatedNode].Store.commitBatch = func(batch *pebble.Batch) error {
				if first.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
				return batch.Commit(pebble.Sync)
			}
			requests := []message.FetcherRequest{{URI: "https://child.test/page", Origin: analysis.URI}}
			child, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			trapBefore := sources[trapNode].Store.syncCommits.Load()
			go func() {
				handled, err := q.CommitAnalysis(child, "delivery", analysis, requests, nil)
				if !handled && err == nil {
					err = errors.New("native analysis was not handled")
				}
				done <- err
			}()
			<-entered
			deadline := time.Now().Add(3 * time.Second)
			for sources[trapNode].Store.syncCommits.Load() == trapBefore && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if sources[trapNode].Store.syncCommits.Load() == trapBefore {
				t.Fatal("trap owner waited for independent repeated owner")
			}
			for _, source := range sources {
				if source.Store.view.Load().Pending != 0 {
					t.Fatal("children published before both analyses completed")
				}
			}
			if cancelDelivery {
				cancel()
			}
			once.Do(func() { close(release) })
			if err := <-done; cancelDelivery && !errors.Is(err, context.Canceled) || !cancelDelivery && err != nil {
				t.Fatal("analysis completion did not join both owners", err)
			}
			if len(q.reportWake) != 1 {
				t.Fatal("report notifications escaped the durable join or error wake was lost", len(q.reportWake))
			}
			// Retry uses the same identities even when one analysis committed
			// before cancellation. It must publish exactly one child.
			if _, err := q.CommitAnalysis(ctx, "delivery", analysis, requests, nil); err != nil {
				t.Fatal("joined analysis could not replay", err)
			}
			var pending uint64
			for _, source := range sources {
				pending += source.Store.view.Load().Pending
			}
			if pending != 1 {
				t.Fatal("replay lost or duplicated discoveries", pending)
			}
		})
	}
}

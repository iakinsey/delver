package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestConcurrentNativeDeliveriesWithSimilarTemplatesCompleteWithoutConflictErrors(t *testing.T) {
	for _, independent := range []bool{false, true} {
		t.Run(fmt.Sprint(independent), func(t *testing.T) {
			ConcurrentNativeDeliveriesWithSimilarTemplatesCompleteWithoutConflictErrorsMode(t, independent)
		})
	}
}

func ConcurrentNativeDeliveriesWithSimilarTemplatesCompleteWithoutConflictErrorsMode(t *testing.T, independent bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	m, _ := NewManifest("pebble", strings.Repeat("4", 64), 4, 64<<20)
	if independent {
		m.DetectorFormat = 2
	}
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if independent {
		if err = l.EnableConcurrentEvidence(); err != nil {
			t.Fatal(err)
		}
	}
	d, err := NewDetector(l, frontier.EvidenceAnalyzer{Repeated: repetition.Default(), Epoch: "epoch"}, checkedPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	start := make(chan struct{})
	failures := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			<-start
			host := fmt.Sprintf("site-%d.test", i)
			signature := make(trap.HashVector, 64)
			for j := range signature {
				signature[j] = uint64(j + 1)
			}
			signature[0] = uint64(1000 + i)
			o := trap.Observation{URI: "https://" + host + "/", Site: host, Signature: signature, Tokens: 20}
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: o.URI, Host: host}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.TextField: "harmless synthetic material covering astronomy literature music engineering history", features.AdversarialField: features.Adversarial{Structure: &o}}}
			_, err := d.AccumulateEvidence(ctx, fmt.Sprint(i), c, features.URIs{"https://destination.test/"}, true)
			failures <- err
		}(i)
	}
	close(start)
	wait.Wait()
	close(failures)
	failed := 0
	for err := range failures {
		if err != nil {
			failed++
			t.Log(err)
		}
	}
	l.operationMu.Lock()
	locks, fences := len(l.operations), len(l.evidenceKeys)
	l.operationMu.Unlock()
	if locks != 0 || fences != 0 {
		t.Fatalf("leaked preparation ownership: locks=%d fences=%d", locks, fences)
	}
	if failed != 0 {
		t.Fatalf("%d of 32 independent deliveries failed", failed)
	}
}

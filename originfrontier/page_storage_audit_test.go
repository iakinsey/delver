package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

type nativeAuditHookWriter struct {
	bytes.Buffer
	hook func()
}

func (w *nativeAuditHookWriter) Write(b []byte) (int, error) {
	if w.hook != nil {
		hook := w.hook
		w.hook = nil
		hook()
	}
	return w.Buffer.Write(b)
}

type nativeAuditFailWriter struct{}

func (nativeAuditFailWriter) Write([]byte) (int, error) {
	return 0, errors.New("controlled audit output failure")
}

func TestNativeStorageAuditPinsConsistentStateWithoutHoldingOwnersDuringDownload(t *testing.T) {
	ctx := context.Background()
	q, _ := parallelRoutingQueue(t)
	if _, err := q.Discover(ctx, []message.FetcherRequest{{URI: "http://snapshot.test/a"}}, true); err != nil {
		t.Fatal(err)
	}
	var first bytes.Buffer
	before, err := q.Audit(ctx, &first, nil)
	if err != nil || !before.Complete || before.LiveKeys == 0 {
		t.Fatal(before, err)
	}
	var output nativeAuditHookWriter
	output.hook = func() {
		if _, err := q.Audit(ctx, io.Discard, nil); err == nil {
			t.Fatal("concurrent administrative audit accepted")
		}
		if n, err := q.Discover(ctx, []message.FetcherRequest{{URI: "http://snapshot.test/b"}}, true); err != nil || n != 1 {
			t.Fatal("owner remained blocked while streaming", n, err)
		}
	}
	captured, err := q.Audit(ctx, &output, nil)
	if err != nil || captured.LogicalSHA256 != before.LogicalSHA256 || captured.LiveKeys != before.LiveKeys {
		t.Fatal("snapshot changed during streaming", captured, before, err)
	}
	after, err := q.Audit(ctx, io.Discard, nil)
	if err != nil || after.LogicalSHA256 == before.LogicalSHA256 {
		t.Fatal("later committed work not visible", after, err)
	}
	if strings.Contains(output.String(), "snapshot.test") {
		t.Fatal("audit exposed destination metadata")
	}
	decoder := json.NewDecoder(bytes.NewReader(output.Bytes()))
	var row map[string]interface{}
	if err = decoder.Decode(&row); err != nil || row["version_statistics_available"] != false {
		t.Fatal("unsupported engine statistics not identified", row, err)
	}
	if err = decoder.Decode(&row); err != nil || row["complete"] != true {
		t.Fatal("missing final completion marker", row, err)
	}
}

func TestNativeStorageAuditCancellationPolicyChangeAndOutputFailureReleaseViews(t *testing.T) {
	for _, mode := range []string{"cancel", "policy", "writer"} {
		t.Run(mode, func(t *testing.T) {
			q, _ := parallelRoutingQueue(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := q.Discover(ctx, []message.FetcherRequest{{URI: "http://protected.test/a"}}, true); err != nil {
				t.Fatal(err)
			}
			var output nativeAuditHookWriter
			var writer io.Writer = &output
			if mode == "writer" {
				writer = nativeAuditFailWriter{}
			} else {
				output.hook = func() {
					if mode == "cancel" {
						cancel()
						return
					}
					if _, err := q.options.Policy.Trigger("http://protected.test/a", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
						t.Fatal(err)
					}
				}
			}
			result, err := q.Audit(ctx, writer, nil)
			if err == nil || result.Complete || strings.Contains(output.String(), `"complete":true`) {
				t.Fatal("failed audit claimed completion", result, err)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if mode == "policy" && !errors.Is(err, protection.ErrChanged) {
				t.Fatal(err)
			}
			if _, err = q.Discover(context.Background(), []message.FetcherRequest{{URI: "http://unrelated.test/"}}, true); err != nil {
				t.Fatal("audit failure blocked unrelated work", err)
			}
			if _, err = q.Audit(context.Background(), io.Discard, nil); err != nil {
				t.Fatal("audit leaked its ownership gate", err)
			}
		})
	}
}

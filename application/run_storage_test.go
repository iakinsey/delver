package application

import (
	"encoding/json"
	"testing"

	"github.com/iakinsey/delver/config"
)

func TestFixedSeedSubsetPreservesPublicationCheckpoint(t *testing.T) {
	old := config.Worker{Name: "seeds", Type: "fixed_seed_publisher", Once: true, Outbox: "seeds", Parameters: json.RawMessage(`{"uris":["http://a.test/","http://b.test/"],"opaque":9007199254740993}`)}
	for _, tc := range []struct {
		name, raw string
		unchanged bool
	}{
		{"remove", `{"uris":["http://b.test/"],"opaque":9007199254740993}`, true},
		{"reorder", `{"opaque":9007199254740993,"uris":["http://b.test/","http://a.test/"]}`, true},
		{"remove all", `{"uris":[],"opaque":9007199254740993}`, true},
		{"add", `{"uris":["http://a.test/","http://c.test/"],"opaque":9007199254740993}`, false},
		{"changed opaque integer", `{"uris":["http://a.test/"],"opaque":9007199254740994}`, false},
		{"invalid", `{"uris":123}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := old
			next.Parameters = json.RawMessage(tc.raw)
			if got := seedSourceSubset(old, next); got != tc.unchanged {
				t.Fatalf("subset=%v want %v", got, tc.unchanged)
			}
			// No checkpoint resource: a reset is observable as an explicit error.
			err := resetChangedSources(config.Application{Workers: []config.Worker{old}}, config.Application{Workers: []config.Worker{next}})
			if (err == nil) != tc.unchanged {
				t.Fatalf("reset error=%v", err)
			}
		})
	}
	next := old
	next.Outbox = "other"
	if seedSourceSubset(old, next) {
		t.Fatal("changed destination retained checkpoint")
	}
	next = old
	next.Type = "custom_source"
	if seedSourceSubset(old, next) {
		t.Fatal("custom source treated as fixed seeds")
	}
}

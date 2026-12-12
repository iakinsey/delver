package application

import (
	"github.com/iakinsey/delver/config"
	"testing"
)

func TestPressureTracksCustomRoutesWithoutGatingFetchInput(t *testing.T) {
	queues := downstreamPressureQueues([]config.Worker{
		{Type: "source", Outbox: "seeds"},
		{Type: "custom_admission", Inbox: "seeds", Outbox: "requests"},
		{Type: "http_fetcher", Inbox: "requests", Outbox: "fetched"},
		{Type: "custom_extractor", Inbox: "fetched", Outbox: "analyzed"},
		{Type: "custom_discovery", Inbox: "analyzed", Outbox: "results"},
		{Type: "custom_sink", Inbox: "results"},
		{Type: "feedback", Inbox: "analyzed", Outbox: "requests"},
	})
	if len(queues) != 3 || !queues["fetched"] || !queues["analyzed"] || !queues["results"] || queues["requests"] || queues["seeds"] {
		t.Fatal(queues)
	}
}

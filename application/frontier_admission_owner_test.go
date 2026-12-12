package application

import (
	"encoding/json"
	"testing"

	"github.com/iakinsey/delver/config"
	"github.com/stretchr/testify/require"
)

func TestPublisherAdmissionOwnership(t *testing.T) {
	for _, variant := range []string{"connected", "seeds-connected", "publisher-self", "publisher-self-once", "publisher-self-custom", "no-publisher", "different-store", "custom-resource", "custom-publisher", "once", "worker-manager", "custom-accumulator", "invalid-reference", "missing-reference"} {
		t.Run(variant, func(t *testing.T) {
			accumulator := config.Worker{Type: "frontier_accumulator", Parameters: json.RawMessage(`{"frontier_store":"frontier","opaque":9007199254740993}`)}
			publisher := config.Worker{Type: "frontier_publisher", Manager: "job", Parameters: json.RawMessage(`{"frontier_store":"frontier"}`)}
			resource := config.Resource{Name: "frontier", Type: "frontier_store"}
			switch variant {
			case "publisher-self":
				accumulator = publisher
			case "publisher-self-once":
				publisher.Once = true
				accumulator = publisher
			case "publisher-self-custom":
				resource.Type = "custom_frontier"
				accumulator = publisher
			case "seeds-connected":
				accumulator.Type = "frontier_admission"
			case "different-store":
				publisher.Parameters = json.RawMessage(`{"frontier_store":"other"}`)
			case "custom-resource":
				resource.Type = "custom_frontier"
			case "custom-publisher":
				publisher.Type = "custom_publisher"
			case "once":
				publisher.Once = true
			case "worker-manager":
				publisher.Manager = "worker"
			case "custom-accumulator":
				accumulator.Type = "custom_accumulator"
			case "invalid-reference":
				accumulator.Parameters = json.RawMessage(`{"frontier_store":7}`)
			case "missing-reference":
				accumulator.Parameters = json.RawMessage(`{}`)
			}
			app := config.Application{Resources: []config.Resource{resource}, Workers: []config.Worker{accumulator, publisher}}
			if variant == "no-publisher" {
				app.Workers = app.Workers[:1]
			}
			before, _ := json.Marshal(app)
			require.Equal(t, (variant == "connected" || variant == "seeds-connected" || variant == "publisher-self"), publisherOwnsAdmission(app, accumulator))
			after, _ := json.Marshal(app)
			require.Equal(t, string(before), string(after), "preparation must not rewrite custom configuration")
		})
	}
}

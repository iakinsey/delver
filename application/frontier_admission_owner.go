package application

import (
	"context"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/frontier"
)

func (p *preparedApplication) flushFinalRepeatedProjection(ctx context.Context) error {
	if p.reporting == nil {
		return nil
	}
	for _, resource := range p.resources {
		if store, ok := resource.(*frontier.Store); ok {
			if err := store.DrainRepeatedProjection(ctx, p.reporting); err != nil {
				return err
			}
		}
	}
	return nil
}

// Keep immediate admission for custom resources and pipelines without a
// recurring publisher over the same native frontier.
func publisherOwnsAdmission(app config.Application, accumulator config.Worker) bool {
	if accumulator.Type != "frontier_accumulator" && accumulator.Type != "frontier_admission" && accumulator.Type != "frontier_publisher" {
		return false
	}
	return nativePublisherCount(app, accumulator) > 0
}

func nativePublisherCount(app config.Application, owner config.Worker) int {
	name, err := getResourceName(owner.Parameters, "frontier_store")
	if err != nil || name == "" {
		return 0
	}
	native := false
	for _, resource := range app.Resources {
		if resource.Name == name && resource.Type == "frontier_store" {
			native = true
			break
		}
	}
	if !native {
		return 0
	}
	count := 0
	for _, publisher := range app.Workers {
		if publisher.Type != "frontier_publisher" || publisher.Manager != "job" || publisher.Once {
			continue
		}
		store, err := getResourceName(publisher.Parameters, "frontier_store")
		if err == nil && store == name {
			count++
		}
	}
	return count
}

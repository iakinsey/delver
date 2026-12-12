package originfrontier

import (
	"context"
	"errors"
)

// Rejected runtime candidate retained only for reproducible benchmark comparisons.
// One destination turn pins history once and hands its bounded discovery group
// to the resident owner once. Transient positions preserve each source receipt;
// graph edges and durable acknowledgment identities are not coalesced here.
func (q *PagedQueue) filterRoutedInputs(ctx context.Context, node int, inputs []NativeEffects) ([]NativeEffects, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(inputs) > 128 {
		return nil, errors.New("bounded routing input group required")
	}
	count := 0
	for i := range inputs {
		count += len(inputs[i].Work)
		if count > 128 {
			return nil, errors.New("bounded routing discovery group required")
		}
	}
	puts := make([]readyCommand, 0, count)
	for i := range inputs {
		for _, work := range inputs[i].Work {
			puts = append(puts, readyCommand{work: work, migrationPosition: i})
		}
	}
	if len(puts) == 0 {
		return inputs, nil
	}
	answer := q.filterPageDiscoveries(ctx, node, puts)
	if answer.err != nil {
		return nil, answer.err
	}
	counts := make([]int, len(inputs))
	for _, put := range answer.puts {
		counts[put.migrationPosition]++
	}
	for i := range inputs {
		inputs[i].Work = nil
		if counts[i] > 0 {
			inputs[i].Work = make([]Work, 0, counts[i])
		}
	}
	for _, put := range answer.puts {
		inputs[put.migrationPosition].Work = append(inputs[put.migrationPosition].Work, put.work)
	}
	return inputs, nil
}

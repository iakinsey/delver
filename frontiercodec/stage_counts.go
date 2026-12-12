package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"math"
)

type stageCounts struct {
	Events int64 `json:"events"`
	Chunks int64 `json:"chunks"`
}

func readStageCounts(ctx context.Context, r Reader) (stageCounts, error) {
	raw, err := r.Get(ctx, []byte("native/stage-counts"))
	if errors.Is(err, ErrNotFound) {
		return stageCounts{}, nil
	}
	if err != nil {
		return stageCounts{}, err
	}
	var n stageCounts
	err = json.Unmarshal(raw, &n)
	if n.Events < 0 || n.Chunks < 0 {
		return n, errors.New("invalid staged counts")
	}
	return n, err
}
func adjustStageCounts(ctx context.Context, b *bufferedEngine, events, chunks int64) error {
	n, err := readStageCounts(ctx, b)
	if err != nil {
		return err
	}
	if events > 0 && n.Events > math.MaxInt64-events || chunks > 0 && n.Chunks > math.MaxInt64-chunks {
		return errors.New("staging counter overflow")
	}
	n.Events += events
	n.Chunks += chunks
	if n.Events < 0 || n.Chunks < 0 {
		return errors.New("staging counter underflow")
	}
	raw, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return b.Commit(ctx, []Mutation{{Record: Record{[]byte("native/stage-counts"), raw}}})
}

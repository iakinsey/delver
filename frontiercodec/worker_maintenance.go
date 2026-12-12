package frontiercodec

import (
	"context"
	"time"

	"github.com/iakinsey/delver/frontier"
)

// The experimental constructor rejects finite retention and recrawls. No
// expiration work is eligible in this mode. Physical compaction remains the
// embedded engine's responsibility; this is not a retention implementation.
func (s *WorkerStore) Cleanup(ctx context.Context, _ time.Time) (int, error) { return 0, ctx.Err() }

var _ frontier.FrontierStore = (*WorkerStore)(nil)

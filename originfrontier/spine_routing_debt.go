package originfrontier

import (
	"errors"
	"math"
)

// Older outbox parts precede the durable watermark. Their count remains
// visible separately until ordinary delivery drains them; unknown work is
// never represented as a zero-sized backlog.
func adjustRoutingDebt(view *spineView, before, after *RoutingPart) error {
	if before != nil && before.Sequence >= view.routingTrackFrom {
		work, edges := uint64(len(before.Work)), uint64(len(before.Edges))
		if view.RoutingTracked == 0 || view.RoutingWork < work || view.RoutingEdges < edges {
			return errors.New("routing work counter underflow")
		}
		view.RoutingTracked--
		view.RoutingWork -= work
		view.RoutingEdges -= edges
	}
	if after != nil && after.Sequence >= view.routingTrackFrom {
		work, edges := uint64(len(after.Work)), uint64(len(after.Edges))
		if view.routingTrackFrom == 0 || view.RoutingTracked == math.MaxUint64 || math.MaxUint64-view.RoutingWork < work || math.MaxUint64-view.RoutingEdges < edges {
			return errors.New("invalid routing work accounting")
		}
		view.RoutingTracked++
		view.RoutingWork += work
		view.RoutingEdges += edges
	}
	return nil
}

package originfrontier

// Internal storage seam for comparing the page ledgers. Worker and queue
// contracts are unchanged; this is not a registration or plugin API.
import (
	"context"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
)

type pageBackend interface {
	Append(context.Context, string, []Work) (PageEvent, error)
	Frame(context.Context, int64) (PageEvent, error)
	Read(context.Context, int64) ([]PageEvent, error)
	BuildOriginDirectory(context.Context) (bool, error)
	PromoteDueOrigins(context.Context, int64) error
	ReadyOriginHeads(context.Context, PageOriginHead, int, ...Strategy) ([]PageOriginHead, error)
	FrameDeliveries(context.Context, int64) (map[int]PageDeliveryState, error)
	SaveDelivery(context.Context, int64, int, string, []types.Message) error
	RetryDelivery(context.Context, int64, int, string, int) error
	FailDelivery(context.Context, int64, int, string, Work, int) error
	Complete(context.Context, int64, []int) (bool, error)
	Counters(context.Context) (map[string]int64, error)
	Cleanup(context.Context, int64, func(string) bool, bool) (int64, int, int, int, bool, error)
	CleanupFailed(context.Context, int64, int, func(string) bool, bool) (int64, int, int, bool, error)
	Failed(context.Context, int, int) ([]queue.FailedRecord, error)
	RecoverFailed(context.Context, int64, int, bool) error
	SetController(*flow.Controller)
	Close() error
}

func (p *PageEvents) SetController(controller *flow.Controller) { p.controller.Store(controller) }

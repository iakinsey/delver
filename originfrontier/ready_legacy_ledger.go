package originfrontier

import (
	"context"
	"time"

	"github.com/iakinsey/delver/types"
)

// The standalone comparison fixtures retain their old ledger through this
// private seam. The production resident scheduler does not construct or link
// that implementation. This changes no worker, message or queue contract.
type originLedger interface {
	Close() error
	Offer(context.Context, []Work) ([]Work, error)
	Stage(context.Context, []Work) ([]Work, error)
	Promote(context.Context, int) ([]Work, error)
	ReadyOrigins(context.Context, string, int) ([]string, error)
	ReadyPage(context.Context, string, Strategy, int) ([]StoredRequest, error)
	wakeReadyOrigins(context.Context, time.Time) error
	nativeCounters(context.Context) (int64, int64, int64, int64, error)
	Finish(context.Context, uint64, string, bool, string, int) error
	saveOutcome(context.Context, uint64, string, []types.Message, *OriginBackoff) (int64, error)
	CleanupAdmissionPage(context.Context, int64, func(string) bool, bool) (int64, int, bool, error)
	CleanupPage(context.Context, uint64, func(string) bool, bool) (OriginCleanupPage, error)
	hasPendingMessage(context.Context, uint64, string) (bool, error)
	pendingMessageIDs(context.Context, []uint64) (map[uint64]string, error)
}

func originLedgers(stores []*OriginStore) []originLedger {
	out := make([]originLedger, len(stores))
	for i, store := range stores {
		if store != nil {
			out[i] = store
		}
	}
	return out
}

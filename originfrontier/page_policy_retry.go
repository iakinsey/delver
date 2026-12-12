package originfrontier

import (
	"context"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
)

// A retry writes delivery bookkeeping, but its retained page/outbox can still
// refer to a newly blocked referrer. Sanitize that bounded existing frame before
// retrying; an allowed destination must not become a cancelled destination.
func (q *PagedQueue) cleanRetryReferences(m types.Message, w Work, node int, ref readyRequestMetadata) (types.Message, Work, error) {
	native, ok := q.backends[node].(*SpinePageBackend)
	if !ok {
		return m, w, protection.ErrBlocked
	}
	_, match, err := q.options.Policy.DestinationPayloadFilter()
	if err != nil {
		return m, w, err
	}
	after := (ref.PageSequence << 7) + int64(ref.PageSlot) - 1
	if _, _, _, _, _, err = native.Cleanup(context.Background(), after, match, true); err != nil {
		return m, w, err
	}
	// Only the bounded active suffix at this owner is inspected. The target
	// delivery is first; its durable page has already committed above.
	cached := q.owners[node].call(context.Background(), readyCommand{kind: "purge_active", match: match, cursor: w.ID - 1})
	if cached.err != nil {
		return m, w, cached.err
	}
	raw, _, err := protection.SanitizeJSON(m.Message, match)
	if err != nil {
		return m, w, err
	}
	m.Message = raw
	updated, _, _, err := q.pageDelivery(m, "identify")
	if err != nil {
		return m, w, err
	}
	m.LastError = q.options.Policy.FailureCause(m.LastError)
	updated.LastError = m.LastError
	return m, updated, nil
}

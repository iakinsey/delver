package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
)

type ReplayLedger struct {
	Version              int    `json:"version"`
	URLIDCeiling         uint64 `json:"url_id_ceiling"`
	OriginIDCeiling      uint64 `json:"origin_id_ceiling"`
	Sequence             int64  `json:"sequence"`
	RepeatedDispatchStep uint64 `json:"repeated_dispatch_step"`
}

// ReplayAllocationLedger preserves allocation watermarks even when the highest
// allocated record was already deleted or retained only as a replay obligation.
func (s *Store) ReplayAllocationLedger(ctx context.Context) (out ReplayLedger, err error) {
	out.Version = 1
	err = s.view(func(tx *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, read := range []func() error{
			func() error { return catalogRead(tx, []byte("mc/url-sequence"), &out.URLIDCeiling) },
			func() error { return catalogRead(tx, []byte("mc/origin-sequence"), &out.OriginIDCeiling) },
			func() error { return readStored(tx, "meta/sequence", &out.Sequence) },
			func() error { return readStored(tx, "repeated/dispatch_step", &out.RepeatedDispatchStep) },
		} {
			if err := read(); err != nil && err != badger.ErrKeyNotFound {
				return err
			}
		}
		if out.Sequence < 0 {
			return fmt.Errorf("negative captured sequence watermark")
		}
		if out.URLIDCeiling < uint64(out.Sequence) {
			out.URLIDCeiling = uint64(out.Sequence)
		}
		return nil
	})
	return
}

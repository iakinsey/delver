package report

import (
	"context"
	"errors"
)

type nativeURLWriter struct{ writer Writer }

// BindNativeURLWriter preserves the existing transport reporting interface
// after an explicit accounting cutover. It never disables response or redirect
// reporting, and refuses activation before the receipt migration completes.
func (s *Store) BindNativeURLWriter(ctx context.Context, writer Writer) (func(), error) {
	if writer == nil {
		return nil, errors.New("native URL writer required")
	}
	active, err := s.NativeURLAccountingActive(ctx)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, errors.New("native URL accounting must be active before binding")
	}
	binding := &nativeURLWriter{writer: writer}
	if !s.nativeURLWriter.CompareAndSwap(nil, binding) {
		return nil, errors.New("native URL writer is already bound")
	}
	return func() { s.nativeURLWriter.CompareAndSwap(binding, nil) }, nil
}

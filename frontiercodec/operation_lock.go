package frontiercodec

import "context"

type operationLock struct {
	token      chan struct{}
	references int
}

// Entries exist only while an owner or waiter uses the identity. The map mutex
// is never held during storage work or while waiting for ownership.
func (l *Lab) lockOperation(id string) func() {
	unlock, _ := l.lockOperationContext(context.Background(), id)
	return unlock
}

func (l *Lab) lockOperationContext(ctx context.Context, id string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.operationMu.Lock()
	if l.operations == nil {
		l.operations = map[string]*operationLock{}
	}
	lock := l.operations[id]
	if lock == nil {
		lock = &operationLock{token: make(chan struct{}, 1)}
		lock.token <- struct{}{}
		l.operations[id] = lock
	}
	lock.references++
	l.operationMu.Unlock()
	releaseReference := func() {
		l.operationMu.Lock()
		lock.references--
		if lock.references == 0 {
			delete(l.operations, id)
		}
		l.operationMu.Unlock()
	}
	select {
	case <-ctx.Done():
		releaseReference()
		return nil, ctx.Err()
	case <-lock.token:
	}
	return func() { lock.token <- struct{}{}; releaseReference() }, nil
}

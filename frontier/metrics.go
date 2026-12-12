package frontier

import (
	"errors"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"time"
)

func (s *Store) SetFlow(controller *flow.Controller) { s.controller.Store(controller) }
func (s *Store) publicationMetric(name string, n int64) {
	if v := s.controller.Load(); v != nil {
		v.(*flow.Controller).Counter("publication_"+name, n)
	}
}
func (s *Store) measure(start time.Time, err error) {
	if value := s.controller.Load(); value != nil {
		c := value.(*flow.Controller)
		c.Measure("frontier_storage", time.Since(start))
		c.Counter("storage_operations", 1)
		if errors.Is(err, badger.ErrConflict) {
			c.Counter("storage_conflicts", 1)
		} else if err != nil && !errors.Is(err, badger.ErrTxnTooBig) && err != ErrCooling && err != ErrCapacity && err != ErrRejected && err != ErrDispatchBudget && err != ErrTrapExcluded {
			c.Counter("storage_failures", 1)
		}
	}
}
func (s *Store) update(fn func(*badger.Txn) error) error {
	start := time.Now()
	err := s.db.Update(fn)
	s.measure(start, err)
	if err == nil {
		s.refreshOriginReadView()
	}
	return err
}
func (s *Store) view(fn func(*badger.Txn) error) error {
	start := time.Now()
	err := s.db.View(fn)
	s.measure(start, err)
	return err
}

func (s *Store) publisherScanTimings(timings [4]time.Duration) {
	if v := s.controller.Load(); v != nil {
		c := v.(*flow.Controller)
		names := [4]string{"publisher_scan_reserved", "publisher_scan_retries", "publisher_scan_normal", "publisher_scan_repeated"}
		for n, d := range timings {
			if d > 0 {
				c.Measure(names[n], d)
			}
		}
	}
}

func (s *Store) publisherDuration(name string, d time.Duration) {
	if v := s.controller.Load(); v != nil {
		v.(*flow.Controller).Measure(name, d)
	}
}

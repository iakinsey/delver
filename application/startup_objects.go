package application

import "github.com/iakinsey/delver/types"

type startupObjectReconciler interface {
	Reconcile(map[types.UUID]bool) error
}

// This is startup orphan collection, not protection cleanup. Custom stores
// retain the existing conservative reference scan unless they declare that
// there is nothing to reconcile. Workers have not started writing objects yet.
func reconcileStartupObjects(resources map[string]interface{}) error {
	var stores []startupObjectReconciler
	for _, resource := range resources {
		store, ok := resource.(startupObjectReconciler)
		if !ok {
			continue
		}
		if native, ok := resource.(interface{ ReconciliationRequired() (bool, error) }); ok {
			needed, err := native.ReconciliationRequired()
			if err != nil {
				return err
			}
			if !needed {
				continue
			}
		}
		stores = append(stores, store)
	}
	if len(stores) == 0 {
		return nil
	}
	retained := map[types.UUID]bool{}
	for _, resource := range resources {
		if source, ok := resource.(interface{ ReferencedObjects() ([]types.UUID, error) }); ok {
			refs, err := source.ReferencedObjects()
			if err != nil {
				return nil
			} // Existing conservative failure behavior.
			for _, key := range refs {
				retained[key] = true
			}
		}
	}
	for _, store := range stores {
		if err := store.Reconcile(retained); err != nil {
			return err
		}
	}
	return nil
}

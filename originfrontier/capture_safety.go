package originfrontier

import (
	"errors"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

// SanitizeCapturedWork shares the native queue's existing cleanup policy. It
// exposes only a data transformation, not a scheduling or storage interface.
func SanitizeCapturedWork(work Work, policy *protection.Policy) (Work, bool, bool, error) {
	if policy == nil {
		return work, false, false, errors.New("current replay policy required")
	}
	if err := policy.HealthError(); err != nil {
		return work, false, false, err
	}
	row, drop, changed, err := cleanStoredRequest(StoredRequest{Work: work}, func(raw string) bool { return pageBlockedURL(policy, raw) })
	return row.Work, drop, changed, err
}

// SanitizeCapturedFamilies reuses native report-input cleanup for private
// metadata fixtures, including associations across separate update records.
func SanitizeCapturedFamilies(updates []repetition.Update, policy *protection.Policy) ([]repetition.Update, bool, error) {
	if policy == nil {
		return nil, false, errors.New("current replay policy required")
	}
	if err := policy.HealthError(); err != nil {
		return nil, false, err
	}
	clean, changed := cleanRepeatedProjection(updates, func(raw string) bool { return pageBlockedURL(policy, raw) })
	return clean, changed, nil
}

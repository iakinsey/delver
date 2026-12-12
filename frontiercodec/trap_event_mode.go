package frontiercodec

import "errors"

// Strict manifest fencing precedes the first compact event. Only inactive,
// exclusively owned storage can activate this experimental representation.
func (l *Lab) enableTrapEvents() error {
	if l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return errors.New("compact family activation requires inactive owned storage")
	}
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	m := l.manifest
	if m.TrapEvents {
		return nil
	}
	m.Version = 8
	m.TrapEvents = true
	m.DetectorFormat = 2
	if err := WriteManifest(l.root, m); err != nil {
		return err
	}
	l.setManifestLocked(m)
	return nil
}

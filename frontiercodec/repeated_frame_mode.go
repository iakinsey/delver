package frontiercodec

import (
	"errors"
	"github.com/iakinsey/delver/repetition"
)

// Existing families remain readable during incremental conversion. Format7
// fences older executables before the first framed family is published.
func (l *Lab) EnableRepeatedFrames() error {
	if !l.concurrentEvidence.Load() || l.workerStarted.Load() || l.closed.Load() || l.fenced.Load() {
		return errors.New("repeated frames require exclusive concurrent-evidence startup")
	}
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	m := l.manifest
	m.Version = 7
	m.RepeatedFrames = true
	if err := WriteManifest(l.root, m); err != nil {
		return err
	}
	l.setManifestLocked(m)
	l.repeatedFrames.Store(true)
	return nil
}

// Match the existing Profile JSON snapshot: empty hash vectors encode as null.
func cloneRepeatedFamily(f repetition.FamilyState) repetition.FamilyState {
	if f.Evidence != nil {
		f.Evidence = append([]repetition.Evidence{}, f.Evidence...)
	}
	if len(f.Prototype.Structure) == 0 {
		f.Prototype.Structure = nil
	} else {
		f.Prototype.Structure = append([]uint64{}, f.Prototype.Structure...)
	}
	if len(f.Prototype.Text) == 0 {
		f.Prototype.Text = nil
	} else {
		f.Prototype.Text = append([]uint64{}, f.Prototype.Text...)
	}
	if len(f.Prototype.Destinations) == 0 {
		f.Prototype.Destinations = nil
	} else {
		f.Prototype.Destinations = append([]uint64{}, f.Prototype.Destinations...)
	}
	return f
}

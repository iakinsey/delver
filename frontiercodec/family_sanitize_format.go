package frontiercodec

import "context"

// Publish the capability before creating a RetainHead cleanup job. Older
// experimental binaries strictly reject this unknown manifest field instead
// of interpreting the job as deletion of the complete surviving family.
func (l *Lab) requireSanitizedTrapCleanup(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.manifestMu.Lock()
	defer l.manifestMu.Unlock()
	if l.manifest.SanitizedTrapCleanup {
		return nil
	}
	next := l.manifest
	next.SanitizedTrapCleanup = true
	if err := WriteManifest(l.root, next); err != nil {
		l.fenced.Store(true)
		return err
	}
	l.setManifestLocked(next)
	return nil
}

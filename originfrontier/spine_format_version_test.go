package originfrontier

import "testing"

func TestSpineFormatVersionRejectsFutureAndNoncanonicalNames(t *testing.T) {
	for _, raw := range []string{"", "resident-spine-1", "resident-spine-32", "resident-spine-021", "resident-spine-21-extra", "resident-spine-+21", "other-21"} {
		if _, valid := spineFormatVersion([]byte(raw)); valid {
			t.Fatal("unsupported format accepted", raw)
		}
	}
	for _, raw := range []string{"resident-spine-2", "resident-spine-14", "resident-spine-20", "resident-spine-21", "resident-spine-22", "resident-spine-23", "resident-spine-24", "resident-spine-25", "resident-spine-26", "resident-spine-27", "resident-spine-28", "resident-spine-29", "resident-spine-30", "resident-spine-31"} {
		if version, valid := spineFormatVersion([]byte(raw)); !valid || version < 2 || version > 31 {
			t.Fatal("supported format rejected", raw, version)
		}
	}
}

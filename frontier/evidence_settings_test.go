package frontier

import (
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"reflect"
	"testing"
)

func TestEvidenceSettingsDoNotRequireLegacyStore(t *testing.T) {
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		t.Run(mode, func(t *testing.T) {
			repeated := repetition.Default()
			repeated.Mode = mode
			traps := trap.Default()
			p := StoreParams{Path: t.TempDir(), RepeatedPages: &repeated, Traps: &traps}
			pure, err := NewEvidenceAnalyzer(p)
			if err != nil {
				t.Fatal(err)
			}
			existing, err := OpenStore(p)
			if err != nil {
				t.Fatal(err)
			}
			defer existing.Close()
			previous := existing.EvidenceConfiguration()
			if pure.Epoch != previous.Epoch || !reflect.DeepEqual(pure.Repeated, previous.Repeated) || !reflect.DeepEqual(pure.Traps, previous.Traps) {
				t.Fatal("detector settings changed")
			}
			pure.Traps.SiteWindow++
			if p.Traps.SiteWindow == pure.Traps.SiteWindow {
				t.Fatal("settings ownership shared")
			}
		})
	}
}

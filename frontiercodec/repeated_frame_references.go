package frontiercodec

import (
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"net"
	"strings"
)

// Enumerate the same string references as SanitizeJSON without converting
// typed fingerprints/window records through JSON. This is a write-fence helper,
// not content classification. No string-bearing field may be omitted.
func repeatedFrameReferences(f repetition.FamilyState, add func(string) bool) {
	visit := func(value string) {
		protection.References(value, add)
		if !strings.ContainsAny(value, " /\t\r\n") && (strings.Contains(value, ".") || net.ParseIP(value) != nil) {
			add(site.HTTPURL(value))
		}
	}
	for _, v := range []string{f.Bucket, f.Representative, f.ID, f.Epoch, f.Prototype.RequestedURI, f.Prototype.URI, f.Prototype.Site, f.Prototype.Event} {
		visit(v)
	}
	for _, e := range f.Evidence {
		for _, v := range []string{e.Site, e.URI, e.Reason, e.Event, e.Family} {
			visit(v)
		}
	}
}

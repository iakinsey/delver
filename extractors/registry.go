package extractors

import "sync"

const ContentMetadataOnly = "content_metadata_only"
const ContentBodyOutput = "content_body_output"

type Registration struct {
	MetadataOnly bool
	BodyOutput   bool
	Requires     []string
	Factory      func() Extractor
}

var registryMu sync.RWMutex
var registry = map[string]Registration{}

func Register(name string, requires []string, factory func() Extractor, capabilities ...string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	r := Registration{Requires: append([]string(nil), requires...), Factory: factory}
	for _, c := range capabilities {
		r.MetadataOnly = r.MetadataOnly || c == ContentMetadataOnly
		r.BodyOutput = r.BodyOutput || c == ContentBodyOutput
	}
	registry[name] = r
}
func Registered(name string) (Registration, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	r, ok := registry[name]
	r.Requires = append([]string(nil), r.Requires...)
	return r, ok
}

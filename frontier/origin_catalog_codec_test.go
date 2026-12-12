package frontier

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOriginCatalogCodecRejectsUnknownAndMalformedValues(t *testing.T) {
	for _, key := range []string{"mc/unknown", "mc/q/", "mc/r/", "mc/head/", "mc/url/short", "mc/hash/short", "mc/origin/"} {
		_, err := inspectCatalogValue(key, []byte(`{"unexpected":"payload"}`))
		require.Error(t, err, key)
	}
	key := string(catalogID("mc/url/", 1))
	_, err := inspectCatalogValue(key, []byte("not JSON"))
	require.Error(t, err)
	_, err = inspectCatalogValue("mc/url-sequence", []byte("-1"))
	require.Error(t, err)
}

func FuzzOriginCatalogCodec(f *testing.F) {
	f.Add("mc/q/", []byte{1, 2})
	f.Add("mc/r/", []byte{})
	f.Add(string(catalogID("mc/head/", 1)), []byte("mc/r/"))
	f.Fuzz(func(t *testing.T, key string, value []byte) {
		_, _ = inspectCatalogValue(key, value)
	})
}

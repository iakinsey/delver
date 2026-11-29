package content

import (
	"encoding/json"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestQueueDocumentEncodingsAndUnknownFormats(t *testing.T) {
	p, e := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	c := fixture()
	m, e := types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, e)
	for _, document := range []interface{}{m, []types.Message{m, m}, map[string]interface{}{"Message": m, "State": "leased", "Attempts": 3, "Updated": 99}} {
		raw, e := json.Marshal(document)
		require.NoError(t, e)
		clean, proofs, e := Document(raw, repetition.Default(), p)
		require.NoError(t, e)
		require.NotEmpty(t, proofs)
		require.NotContains(t, string(clean), `"ngram"`)
		require.NotContains(t, string(clean), "Body excerpt")
		_, _, e = Document(clean, repetition.Default(), p)
		require.NoError(t, e)
	}
	for _, bad := range []string{`{"unknown":"document"}`, `{"message_type":999,"message":{}}`, `{"message_type":1,"message":{"uri":"http://fixture.test/","text":"unexpected"}}`} {
		_, _, e = Document([]byte(bad), repetition.Default(), p)
		require.Error(t, e)
	}
}

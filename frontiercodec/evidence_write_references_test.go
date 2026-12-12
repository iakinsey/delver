package frontiercodec

import (
	"reflect"
	"testing"
)

func TestCompactMutationWriteReferencesExcludeDeletions(t *testing.T) {
	refs, err := CompactMutationWriteReferences([]Mutation{
		{Record: Record{Key: []byte("repeated/site/removed.test"), Value: []byte(`{"uri":"https://deleted-value.test/"}`)}, Delete: true},
		{Record: Record{Key: []byte("trap/gateway/kept.test"), Value: []byte(`{"uri":"https://destination.test/path"}`)}},
		{Record: Record{Key: []byte("native/evidence-routing"), Value: []byte(`2`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(refs, []string{"http://kept.test/", "https://destination.test/path"}) {
		t.Fatal("incorrect retained write references", refs)
	}
}

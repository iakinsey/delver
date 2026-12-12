package frontiercodec

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestCapturedProjectionPreservesIntegersGenerationAndProvenance(t *testing.T) {
	raw := []byte(`{"id":123,"site":"example.com","http_origin":"https://a.example.com","ordering":{"t":"AAAAAAAAAAE="},"candidate":{"sequence":9007199254740993,"repeated":true,"normal_pinned":false,"origins":[17,18],"state":"pending","request":{"uri":"https://a.example.com/page","origin":"https://source.example.org/","scope_root":"https://seed.example.net/","attempt":2,"depth":3,"hops":4,"request_id":"request-identity","frontier_generation":"original-generation"}}}`)
	row, err := ProjectPrimary(raw)
	if err != nil {
		t.Fatal(err)
	}
	if row.ID != 123 || row.Class != 3 || row.Generation != "original-generation" || !row.Queued || row.URI != "https://a.example.com/page" {
		t.Fatal(row)
	}
	if !bytes.Contains(row.Payload, []byte("9007199254740993")) {
		t.Fatal("large integer changed", string(row.Payload))
	}
	var metadata map[string]json.RawMessage
	if err = json.Unmarshal(row.Payload, &metadata); err != nil {
		t.Fatal(err)
	}
	var request map[string]json.RawMessage
	if err = json.Unmarshal(metadata["request"], &request); err != nil {
		t.Fatal(err)
	}
	if _, found := request["uri"]; found {
		t.Fatal("canonical URL duplicated in opaque payload")
	}
	if string(request["origin"]) != `"https://source.example.org/"` || string(request["scope_root"]) != `"https://seed.example.net/"` || string(metadata["origins"]) != `[17,18]` {
		t.Fatal("provenance changed")
	}
}

func TestExperimentOpenDoesNotCreateFilesInUnrecognizedDirectory(t *testing.T) {
	root := t.TempDir()
	if _, err := Open(root); err == nil {
		t.Fatal("opened non-laboratory storage")
	}
}

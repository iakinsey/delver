package main

import "testing"

func TestNamespaceCensusDoesNotEmitCapturedIdentities(t *testing.T) {
	for key, want := range map[string]string{"repeated/site/private.example": "repeated/site", "native/repeated-source-receipt/private.example/id": "native/repeated-source-receipt", "family/private.example/private-id": "family/other", "private.example/private-id": "other"} {
		if got := namespace([]byte(key)); got != want {
			t.Fatal(key, got, want)
		}
	}
	if run("") == nil {
		t.Fatal("missing capture prerequisite accepted")
	}
}

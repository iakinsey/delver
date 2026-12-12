package main

import (
	"strings"
	"testing"
)

func TestCeilingResponseHasExactConfiguredSize(t *testing.T) {
	for _, size := range []int{8192, 121 << 10, 233 << 10, 1 << 20, 4 << 20} {
		body := ceilingBody("<!doctype html><html><body>", size)
		if len(body) != size || !strings.HasSuffix(body, "</body></html>") || strings.Contains(body, ".onion") {
			t.Fatal("invalid controlled response", size, len(body))
		}
	}
}

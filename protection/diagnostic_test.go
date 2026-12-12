package protection

import (
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFailureCauseIsBoundedRedactedAndPolicyAware(t *testing.T) {
	var p *Policy
	got := p.FailureCause("read https://user:pass@site.test/a?token=private&ok=1: broken pipe")
	for _, secret := range []string{"user:", "pass@", "private"} {
		if strings.Contains(got, secret) {
			t.Fatal(got)
		}
	}
	if !strings.Contains(got, "broken pipe") {
		t.Fatal(got)
	}
	for _, s := range []string{"Authorization: Bearer secret", "Cookie=session=secret", "password=secret"} {
		if got := p.FailureCause(s); strings.Contains(got, "secret") {
			t.Fatal(got)
		}
	}
	for _, text := range []string{"access_token=credential-fixture", "client_secret='credential-fixture with spaces'", "x-api-key=credential-fixture"} {
		if got := p.FailureCause(text); strings.Contains(got, "credential-fixture") {
			t.Fatal("prefixed credential persisted", got)
		}
	}

	if got := p.FailureCause(strings.Repeat("雪", 1000)); len(got) > 1024 || !utf8.ValidString(got) {
		t.Fatal(len(got))
	}
	p, e := Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	_, _ = p.Trigger("http://restricted.test/", "synthetic", "crawl", "run", 0)
	if got := p.FailureCause("read http://restricted.test/page failed"); strings.Contains(got, "restricted.test") {
		t.Fatal(got)
	}
	if got := p.FailureCause("read: no such file or directory"); got != "read: no such file or directory" {
		t.Fatal(got)
	}
}

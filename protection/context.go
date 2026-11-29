package protection

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"golang.org/x/net/html"
	"io"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Assessment contains policy metadata only, never matched text or excerpts.
type Assessment struct {
	RuleID       string `json:"rule_id,omitempty"`
	RuleVersion  int    `json:"rule_version,omitempty"`
	Source       string `json:"source,omitempty"`
	Disposition  string `json:"disposition,omitempty"`
	WindowTokens int    `json:"window_tokens,omitempty"`
}
type contextTerm struct {
	group  int
	tokens []string
}
type contextRule struct {
	starts     map[string][]contextTerm
	groups     [][][]string
	exclusions [][]string
	window     int
	version    int
}

func contextTokens(s string) []string {
	s = normalizedText(s)
	s = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
func cloneRules(in []Rule) []Rule {
	out := append([]Rule{}, in...)
	for i := range out {
		out[i].Phrases = slices.Clone(in[i].Phrases)
		out[i].Exclusions = append([]string{}, in[i].Exclusions...)
		out[i].Groups = make([][]string, len(in[i].Groups))
		for j := range in[i].Groups {
			out[i].Groups[j] = append([]string{}, in[i].Groups[j]...)
		}
	}
	return out
}
func validateContext(r Rule) error {
	if r.Mode != "context" {
		if r.Version != 0 && r.Version != 1 {
			return fmt.Errorf("unsupported phrase rule version")
		}
		if r.Mode != "" && r.Mode != "phrase" {
			return fmt.Errorf("unsupported rule mode")
		}
		if len(r.Groups) > 0 {
			return fmt.Errorf("phrase rules do not accept contextual groups")
		}
		if r.WindowTokens != 0 && (r.WindowTokens < 4 || r.WindowTokens > 128) {
			return fmt.Errorf("phrase context window must be 4–128 tokens")
		}
		if len(r.Exclusions) > 64 {
			return fmt.Errorf("at most 64 context exclusions")
		}
		for _, term := range r.Exclusions {
			n := len(contextTokens(term))
			if n == 0 || n > 8 || utf8.RuneCountInString(term) > 128 {
				return fmt.Errorf("context exclusions require 1–8 tokens and at most 128 characters")
			}
		}
		return nil
	}
	if r.Version != 2 {
		return fmt.Errorf("context rule version must be 2")
	}
	if len(r.Groups) != 3 || r.WindowTokens < 4 || r.WindowTokens > 128 {
		return fmt.Errorf("context rules require three groups and a 4–128 token window")
	}
	for gi, g := range r.Groups {
		if len(g) == 0 || len(g) > 64 {
			return fmt.Errorf("context groups require 1–64 terms")
		}
		for _, s := range g {
			t := contextTokens(s)
			if len(t) == 0 || len(t) > 8 || len(t) > r.WindowTokens || utf8.RuneCountInString(s) > 128 {
				return fmt.Errorf("context terms require 1–8 tokens and at most 128 characters")
			}
			if gi == 0 {
				ambiguous, explicit := false, false
				for _, token := range t {
					switch token {
					case "cp", "cpan", "teen", "young":
						ambiguous = true
					case "child", "children", "underage", "preteen", "prepubescent", "toddler":
						explicit = true
					}
				}
				if ambiguous && !explicit {
					return fmt.Errorf("ambiguous terms cannot establish underage context")
				}
			}
		}
	}
	if len(r.Exclusions) > 64 {
		return fmt.Errorf("at most 64 context exclusions")
	}
	for _, s := range r.Exclusions {
		if n := len(contextTokens(s)); n == 0 || n > 8 || utf8.RuneCountInString(s) > 128 {
			return fmt.Errorf("context exclusions require 1–8 tokens and at most 128 characters")
		}
	}
	return nil
}
func compileContext(r Rule) *contextRule {
	if r.Mode != "context" {
		return nil
	}
	out := &contextRule{starts: map[string][]contextTerm{}, window: r.WindowTokens, version: r.Version, groups: make([][][]string, 3)}
	for i, g := range r.Groups {
		for _, term := range g {
			tokens := contextTokens(term)
			out.groups[i] = append(out.groups[i], tokens)
			out.starts[tokens[0]] = append(out.starts[tokens[0]], contextTerm{i, tokens})
		}
	}
	for _, term := range r.Exclusions {
		out.exclusions = append(out.exclusions, contextTokens(term))
	}
	return out
}
func sameTokens(a, b []string) bool {
	if len(a) < len(b) {
		return false
	}
	for i, v := range b {
		if a[i] != v {
			return false
		}
	}
	return true
}
func (r *contextRule) match(tokens []string, final bool) (bool, bool) {
	if r == nil {
		return false, false
	}
	last := [3]int{-1, -1, -1}
	ends := [3]int{}
	review := false
	for i := range tokens {
		for _, term := range r.starts[tokens[i]] {
			if sameTokens(tokens[i:], term.tokens) {
				last[term.group] = i
				ends[term.group] = i + len(term.tokens)
			}
		}
		if last[0] < 0 || last[1] < 0 || last[2] < 0 {
			continue
		}
		first := min(last[0], last[1], last[2])
		end := max(ends[0], ends[1], ends[2])
		if end-first > r.window {
			continue
		}
		// Inspect the whole bounded context, so an immediately preceding negation
		// cannot be lost just because the first category begins later in the clause.
		begin := max(0, first-r.window)
		if !final && len(tokens) < end+r.window {
			continue
		}
		stop := min(len(tokens), end+r.window)
		excluded := false
		for at := begin; at < stop && !excluded; at++ {
			for _, term := range r.exclusions {
				if at+len(term) <= stop && sameTokens(tokens[at:stop], term) {
					excluded = true
					break
				}
			}
		}
		if !excluded {
			return true, review
		}
		review = true
	}
	return false, review
}

// Match bounded overlapping token blocks instead of allocating a token slice
// proportional to Unicode normalization expansion.
func (r *contextRule) matchText(text string, final bool) (bool, bool) {
	if strings.IndexFunc(text, func(c rune) bool { return unicode.Is(unicode.Cf, c) }) >= 0 {
		text = strings.Map(func(c rune) rune {
			if unicode.Is(unicode.Cf, c) {
				return -1
			}
			return c
		}, text)
	}
	tokens := make([]string, 0, r.window*4+256)
	start := -1
	review := false
	flush := func() (bool, bool) {
		b, v := r.match(tokens, false)
		review = review || v
		if b {
			return true, review
		}
		keep := min(len(tokens), r.window*3+8)
		copy(tokens, tokens[len(tokens)-keep:])
		tokens = tokens[:keep]
		return false, review
	}
	for at, c := range text {
		if unicode.IsLetter(c) || unicode.IsDigit(c) {
			if start < 0 {
				start = at
			}
			continue
		}
		if start >= 0 {
			tokens = append(tokens, text[start:at])
			start = -1
			if len(tokens) == r.window*4+256 {
				if b, v := flush(); b {
					return b, v
				}
			}
		}
	}
	if start >= 0 {
		tokens = append(tokens, text[start:])
	}
	b, v := r.match(tokens, final)
	return b, review || v
}

// contextParts separates title from body and omits executable/style content.
// Plain text takes the allocation-light path. All inputs are inspection windows.
func contextParts(body []byte, title string) (string, string) {
	if !strings.ContainsRune(string(body), '<') {
		return string(body), title
	}
	z := html.NewTokenizer(strings.NewReader(string(body)))
	var text, titles strings.Builder
	inTitle := false
	skip := 0
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if z.Err() == io.EOF {
				break
			}
			break
		}
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			n, _ := z.TagName()
			tag := strings.ToLower(string(n))
			if tag == "script" || tag == "style" {
				if tt != html.SelfClosingTagToken {
					skip++
				}
			}
			if tag == "title" {
				inTitle = true
			}
			if skip == 0 {
				text.WriteByte(' ')
			}
		case html.EndTagToken:
			n, _ := z.TagName()
			tag := strings.ToLower(string(n))
			if (tag == "script" || tag == "style") && skip > 0 {
				skip--
			}
			if tag == "title" {
				inTitle = false
			}
			if skip == 0 {
				text.WriteByte(' ')
			}
		case html.TextToken:
			if skip == 0 {
				if inTitle {
					titles.Write(z.Text())
					titles.WriteByte(' ')
				} else {
					text.Write(z.Text())
					text.WriteByte(' ')
				}
			}
		}
	}
	if title != "" {
		titles.WriteString(title)
	}
	return text.String(), titles.String()
}

// Assess performs detection without changing policy, creating incidents or
// retaining response content. Callers apply the same protection write fences.
func (p *Policy) Assess(raw string, body []byte, title string) Assessment {
	if p == nil {
		return Assessment{}
	}
	u, _ := url.PathUnescape(raw)
	return p.assess(raw, body, title, normalizedText(u), true)
}
func (p *Policy) assess(raw string, body []byte, title, normalizedURL string, final bool) Assessment {
	p.mu.RLock()
	rules := p.compiledRules
	p.mu.RUnlock()
	legacy := normalizedText(string(body))
	var parts [3]string
	prepared := false
	titleChecked, titleComplete := false, false
	sourceFinal := func(i int) bool {
		if final || i == 0 {
			return true
		}
		if i != 1 {
			return false
		}
		if !titleChecked {
			titleComplete = strings.Contains(strings.ToLower(string(body)), "</title>")
			titleChecked = true
		}
		return titleComplete
	}
	var review Assessment
	prepare := func() {
		if prepared {
			return
		}
		bodyText, t := legacy, title
		if strings.ContainsRune(string(body), '<') {
			b, parsedTitle := contextParts(body, title)
			bodyText = normalizedText(b)
			t = parsedTitle
		}
		parts = [3]string{normalizedURL, normalizedText(t), bodyText}
		prepared = true
	}
	for _, r := range rules {
		if r.negative != nil {
			prepare()
			for i, text := range parts {
				for _, phrase := range r.phrases {
					block, ambiguous := r.negative.match(text, phrase, sourceFinal(i))
					a := Assessment{RuleID: r.id, RuleVersion: 1, Source: []string{"url", "title", "body"}[i], WindowTokens: r.negative.window}
					if block {
						a.Disposition = "block"
						return a
					}
					if ambiguous && review.RuleID == "" {
						a.Disposition = "review"
						review = a
					}
				}
			}
			continue
		}
		if r.context == nil {
			for _, phrase := range r.phrases {
				if phraseMatchesJoined(legacy, normalizedURL, phrase) || title != "" && phraseMatches(normalizedText(title), phrase) {
					return Assessment{RuleID: r.id, RuleVersion: 1, Source: "phrase", Disposition: "block"}
				}
			}
			continue
		}
		prepare()
		for i, ts := range parts {
			block, ambiguous := r.context.matchText(ts, sourceFinal(i))
			a := Assessment{RuleID: r.id, RuleVersion: r.context.version, Source: []string{"url", "title", "body"}[i], WindowTokens: r.context.window}
			if block {
				a.Disposition = "block"
				return a
			}
			if ambiguous && review.RuleID == "" {
				a.Disposition = "review"
				review = a
			}
		}
	}
	return review
}
func (p *Policy) upgradeRules() error {
	if reflect.DeepEqual(p.state.Rules, legacyRules()) {
		p.state.Rules = DefaultRules()
		p.state.Revision++
	}
	if p.state.RulesVersion == 0 {
		p.state.RulesVersion = 1
	}
	for _, r := range p.state.Rules {
		if err := validateContext(r); err != nil {
			return err
		}
		if r.Mode == "context" || len(r.Exclusions) > 0 {
			p.state.RulesVersion = 2
		}
	}
	return nil
}

func (p *Policy) rulesDigestLocked() string {
	raw, _ := json.Marshal(struct {
		Version int
		Rules   []Rule
	}{p.state.RulesVersion, p.state.Rules})
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum)
}
func (p *Policy) RulesDigest() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.rulesDigestLocked()
}

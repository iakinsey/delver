package protection

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Optional phrase exclusions retain strict legacy phrase matching when absent.
// A surrounding civic/negated context creates review metadata instead of a block.
type phraseContext struct {
	window     int
	exclusions [][]string
}

func compilePhraseContext(r Rule) *phraseContext {
	if r.Mode == "context" || len(r.Exclusions) == 0 {
		return nil
	}
	window := r.WindowTokens
	if window == 0 {
		window = 32
	}
	p := &phraseContext{window: window}
	for _, s := range r.Exclusions {
		p.exclusions = append(p.exclusions, contextTokens(s))
	}
	return p
}
func tokenRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
func phraseSurroundings(text string, start, end, window int) (int, int, bool) {
	begin := start
	words := 0
	inside := false
	for begin > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:begin])
		word := tokenRune(r)
		if !word && inside && words >= window {
			break
		}
		begin -= size
		if word && !inside {
			words++
		}
		inside = word
	}
	stop := end
	words = 0
	inside = false
	complete := false
	for stop < len(text) {
		r, size := utf8.DecodeRuneInString(text[stop:])
		word := tokenRune(r)
		if !word && inside && words >= window {
			complete = true
			break
		}
		stop += size
		if word && !inside {
			words++
		}
		inside = word
	}
	return begin, stop, complete
}
func (p *phraseContext) match(text, phrase string, final bool) (block, review bool) {
	if phrase == "" {
		return false, false
	}
	for offset := 0; offset <= len(text)-len(phrase); {
		at := strings.Index(text[offset:], phrase)
		if at < 0 {
			break
		}
		at += offset
		end := at + len(phrase)
		offset = at + 1
		if at > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:at])
			if tokenRune(r) {
				continue
			}
		}
		if end < len(text) {
			r, _ := utf8.DecodeRuneInString(text[end:])
			if tokenRune(r) {
				continue
			}
		}
		begin, stop, complete := phraseSurroundings(text, at, end, p.window)
		if !final && !complete {
			continue
		}
		context := text[begin:stop]
		if strings.IndexFunc(context, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) >= 0 {
			context = strings.Map(func(r rune) rune {
				if unicode.Is(unicode.Cf, r) {
					return -1
				}
				return r
			}, context)
		}
		tokens := strings.FieldsFunc(context, func(r rune) bool { return !tokenRune(r) })
		excluded := false
		for i := range tokens {
			for _, term := range p.exclusions {
				if sameTokens(tokens[i:], term) {
					excluded = true
					break
				}
			}
			if excluded {
				break
			}
		}
		if !excluded {
			return true, review
		}
		review = true
	}
	return false, review
}

package repetition

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/iakinsey/delver/site"
)

// Every existing address-regexp alternative requires either :// or a literal
// dot followed by a Unicode letter. This precheck changes no match semantics.
func hasAddressCandidate(text string) bool {
	if strings.Contains(text, "://") {
		return true
	}
	for offset := 0; offset < len(text); {
		next := strings.IndexByte(text[offset:], '.')
		if next < 0 {
			return false
		}
		offset += next + 1
		r, _ := utf8.DecodeRuneInString(text[offset:])
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}
func replaceProfileAddresses(text string, hosts map[string]bool) string {
	if !hasAddressCandidate(text) {
		return text
	}
	var out strings.Builder
	written, seek := 0, 0
	for seek < len(text) {
		start, end := nextProfileAddress(text, seek)
		if start < 0 {
			break
		}
		v := text[start:end]
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") || hosts[site.Key(strings.TrimSuffix(v, "."))] {
			out.WriteString(text[written:start])
			out.WriteString(" address ")
			written = end
		}
		seek = end
	}
	if written == 0 {
		return text
	}
	out.WriteString(text[written:])
	return out.String()
}

// Equivalent to the existing leftmost-first address regexp. Scan each maximal
// domain-character run once instead of starting a regexp machine at every byte
// of long non-address words. URL whitespace is RE2's ASCII \s, not all Unicode
// whitespace; the long-s fold also belongs to the case-insensitive URL pattern.
func nextProfileAddress(text string, from int) (int, int) {
	for i := from; i < len(text); {
		if end := profileURLEnd(text, i); end > i {
			return i, end
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) {
			i += size
			continue
		}
		j, previous, dotted := i+size, r, false
		for j < len(text) {
			next, n := utf8.DecodeRuneInString(text[j:])
			if !unicode.IsLetter(next) && !unicode.IsNumber(next) && next != '.' && next != '-' {
				break
			}
			if previous == '.' && unicode.IsLetter(next) {
				dotted = true
			}
			previous = next
			j += n
		}
		if dotted {
			return i, j
		}
		// A URL may start inside this otherwise nonmatching run: xhttps://a.
		// Only the suffix immediately before ':' can introduce its delimiter.
		if j < len(text) && text[j] == ':' {
			for _, width := range []int{6, 5, 4} {
				start := j - width
				if start > i {
					if end := profileURLEnd(text, start); end > start {
						return start, end
					}
				}
			}
		}
		i = j
	}
	return -1, -1
}

func profileURLEnd(text string, start int) int {
	if len(text)-start < 8 || (text[start] != 'h' && text[start] != 'H') {
		return start
	}
	for i, c := range []byte{'h', 't', 't', 'p'} {
		if text[start+i] != c && text[start+i] != c-('a'-'A') {
			return start
		}
	}
	i := start + 4
	if text[i] == 's' || text[i] == 'S' {
		i++
	} else if strings.HasPrefix(text[i:], "ſ") {
		i += len("ſ")
	}
	if !strings.HasPrefix(text[i:], "://") {
		return start
	}
	i += 3
	first := i
	for i < len(text) {
		switch text[i] {
		case ' ', '\t', '\n', '\f', '\r', '<', '>', '"', '\'':
			if i == first {
				return start
			}
			return i
		}
		i++
	}
	if i == first {
		return start
	}
	return i
}

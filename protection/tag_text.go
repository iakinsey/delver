package protection

import "strings"

// stripTagText preserves the existing <[^>]*> replacement semantics, including
// malformed/nested tags and invalid UTF-8. It does not parse or classify HTML.
func stripTagText(s string) string {
	start := strings.IndexByte(s, '<')
	if start < 0 {
		return s
	}
	end := strings.IndexByte(s[start+1:], '>')
	if end < 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	cursor := 0
	for {
		end += start + 1
		out.WriteString(s[cursor:start])
		out.WriteByte(' ')
		cursor = end + 1
		next := strings.IndexByte(s[cursor:], '<')
		if next < 0 {
			break
		}
		start = cursor + next
		end = strings.IndexByte(s[start+1:], '>')
		if end < 0 {
			break
		}
	}
	out.WriteString(s[cursor:])
	return out.String()
}

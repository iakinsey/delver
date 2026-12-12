package protection

import (
	"regexp"
	"strings"
)

var locations = regexp.MustCompile(`https?://[^\s<>"'\x00\\]+`)

// References is for diagnostic metadata, never response classification. Remove
// an entire diagnostic when it contains a blocked location rather than keeping
// a partial excerpt of its original error.
func References(text string, match func(string) bool) bool {
	original := text
	if match(text) {
		return true
	}
	// Literal URLs are common in saved metadata. The regexp would consume
	// this entire string, whose exact destination was just checked. Preserve
	// its punctuation-trimming check while avoiding that redundant scan.
	if (strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://")) && !strings.ContainsAny(text, " \t\r\n\v\f<>\"'\x00\\") {
		candidate := strings.TrimRight(text, ".,);]")
		return candidate != original && match(candidate)
	}
	return referencesLocations(text, original, match)
}

func referencesLocations(text, original string, match func(string) bool) bool {
	for len(text) > 0 {
		at := locations.FindStringIndex(text)
		if at == nil {
			break
		}
		candidate := strings.TrimRight(text[at[0]:at[1]], ".,);]")
		// An exact destination was already checked above. Metadata cleanup
		// commonly visits literal URLs; repeating their normalization does no
		// additional matching. Distinct substrings and punctuation still check.
		if candidate != original && match(candidate) {
			return true
		}
		text = text[at[1]:]
	}
	return false
}

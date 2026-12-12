package frontier

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// inspectCatalogValue describes the binary index codec to recovery
// tooling. Opaque IDs never become JSON or plaintext copies in exported audits.
func inspectCatalogValue(key string, raw []byte) ([]byte, error) {
	bad := func() ([]byte, error) { return nil, fmt.Errorf("unsupported origin catalog encoding") }
	validID := func(prefix string, suffix int) bool {
		return strings.HasPrefix(key, prefix) && len(key) == len(prefix)+suffix
	}
	for _, prefix := range []string{"mc/url/", "mc/origin-id/", "mc/delay/"} {
		suffix := 8
		if prefix == "mc/delay/" {
			suffix = 16
		}
		if validID(prefix, suffix) {
			if !json.Valid(raw) {
				return bad()
			}
			if prefix == "mc/url/" {
				var c Candidate
				if err := json.Unmarshal(raw, &c); err != nil || c.Request.URI == "" {
					return bad()
				}
			} else {
				var o catalogOrigin
				if err := json.Unmarshal(raw, &o); err != nil || o.ID == 0 || o.Origin == "" {
					return bad()
				}
			}
			return raw, nil
		}
	}
	if key == "mc/order/next" || strings.HasPrefix(key, "mc/order/root/") {
		var id uint64
		if err := json.Unmarshal(raw, &id); err != nil || id == 0 {
			return bad()
		}
		if key != "mc/order/next" {
			prefix := []byte(strings.TrimPrefix(key, "mc/order/root/"))
			if !validCatalogOrderPrefix(prefix) {
				return bad()
			}
		}
		return nil, nil
	}
	if validID("mc/order/node/", 8) {
		var node catalogOrderNode
		if err := json.Unmarshal(raw, &node); err != nil || node.Value == 0 || node.Bit < -1 || node.Bit > 9*(len(node.Min)+1) || node.At < 0 || node.Earliest < 0 || node.Earliest > node.At {
			return bad()
		}
		if !validCatalogReadyKey(node.Min) && !validCatalogPendingKey(node.Min) && !validCatalogReservedKey(node.Min) {
			return bad()
		}
		if node.Bit == -1 {
			if node.Child != [2]uint64{} || node.At != node.Earliest {
				return bad()
			}
		} else if node.Child[0] == 0 || node.Child[1] == 0 || node.Child[0] == node.Child[1] {
			return bad()
		}
		return nil, nil
	}
	if strings.HasPrefix(key, "mc/origin/") {
		var o catalogOrigin
		if err := json.Unmarshal(raw, &o); err != nil || o.ID == 0 || key != "mc/origin/"+o.Origin {
			return bad()
		}
		return raw, nil
	}
	if key == "mc/url-sequence" || key == "mc/origin-sequence" {
		var n uint64
		if err := json.Unmarshal(raw, &n); err != nil {
			return bad()
		}
		return raw, nil
	}
	if validID("mc/hash/", 40) && len(raw) == 0 {
		return nil, nil
	}
	if validID("mc/hash-fence/", 32) && (bytes.Equal(raw, []byte{1}) || len(raw) == 8 && !bytes.Equal(raw, make([]byte, 8))) {
		return nil, nil
	}
	if strings.HasPrefix(key, "mc/q/") {
		index := []byte(key[len("mc/q/"):])
		if len(index) < 10 || !validCatalogClassStrategy(index[8], index[9]) {
			return bad()
		}
		order := 16
		if index[9] == 't' {
			order = 8
		}
		if len(index) != 10+order || len(raw) != 8 {
			return bad()
		}
		return nil, nil
	}
	if strings.HasPrefix(key, "mc/r/") {
		if !validCatalogReadyKey([]byte(key)) || len(raw) != 8 {
			return bad()
		}
		return nil, nil
	}
	if validCatalogReservedKey([]byte(key)) {
		if len(raw) != 8 {
			return bad()
		}
		return nil, nil
	}
	if validID("mc/head/", 10) {
		suffix := []byte(key[len("mc/head/"):])
		if !validCatalogClassStrategy(suffix[8], suffix[9]) || !validCatalogReadyKey(raw) {
			return bad()
		}
		return nil, nil
	}
	return bad()
}

func validCatalogOrderPrefix(prefix []byte) bool {
	if string(prefix) == catalogReservedPrefix {
		return true
	}
	if bytes.HasPrefix(prefix, []byte("mc/r/")) {
		return len(prefix) == len("mc/r/")+2 && validCatalogClassStrategy(prefix[len("mc/r/")], prefix[len("mc/r/")+1])
	}
	if bytes.HasPrefix(prefix, []byte("mc/q/")) {
		return len(prefix) == len("mc/q/")+10 && validCatalogClassStrategy(prefix[len("mc/q/")+8], prefix[len("mc/q/")+9])
	}
	return false
}

func validCatalogPendingKey(key []byte) bool {
	const length = len("mc/q/") + 10
	if len(key) < length || !validCatalogOrderPrefix(key[:length]) {
		return false
	}
	order := 16
	if key[length-1] == 't' {
		order = 8
	}
	return len(key) == length+order
}

func validCatalogClassStrategy(class, strategy byte) bool {
	if class > 3 {
		return false
	}
	if class >= 2 {
		return strategy == 't'
	}
	return strategy == 'b' || strategy == 'd' || strategy == 'h'
}

func validCatalogReadyKey(key []byte) bool {
	prefix := []byte("mc/r/")
	if !bytes.HasPrefix(key, prefix) || len(key) < len(prefix)+2 {
		return false
	}
	key = key[len(prefix):]
	if !validCatalogClassStrategy(key[0], key[1]) {
		return false
	}
	strategy := key[1]
	key = key[2:]
	if strategy == 'h' {
		end := bytes.IndexByte(key, 0)
		if end < 1 {
			return false
		}
		key = key[end+1:]
	}
	order := 16
	if strategy == 't' {
		order = 8
	}
	return len(key) == order+8
}

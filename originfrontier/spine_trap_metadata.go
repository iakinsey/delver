package originfrontier

import (
	"encoding/hex"
	"errors"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"strings"
)

func expandedTrapMetadata(key string) bool {
	return trap.IsMetadataKey(key)
}
func trapMetadataBucket(key string) (int, error) {
	parts := strings.Split(key, "/")
	canonical := ""
	if strings.HasPrefix(key, "native/trap-owner-receipt/pattern/") && len(parts) == 6 {
		canonical = parts[3]
	} else if strings.HasPrefix(key, "trap/survey/") && len(parts) >= 5 {
		if len(parts[2]) != 64 {
			return 0, errors.New("invalid survey epoch")
		}
		switch parts[3] {
		case "family":
			id, e := hex.DecodeString(parts[4])
			if e != nil || len(id) != 12 || len(parts) != 5 {
				return 0, errors.New("invalid survey family")
			}
			return TrapFamilyBucket(parts[4]), nil
		case "site":
			if len(parts) == 5 {
				canonical = parts[4]
			}
		case "pattern":
			if len(parts) == 6 {
				canonical = parts[4]
			}
		}
	} else if len(parts) == 4 && expandedTrapMetadata(key) {
		canonical = parts[2]
	}
	if canonical == "" || site.Key(site.HTTPURL(canonical)) != canonical {
		return 0, errors.New("invalid trap metadata site")
	}
	return readyBucket(canonical, 4096), nil
}

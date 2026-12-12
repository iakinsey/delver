package originfrontier

import (
	"bytes"
	"encoding/binary"
	radix "github.com/hashicorp/go-immutable-radix"
)

func spineClassHead(origin spineOrigin, strategy Strategy, class int) (SpinePage, bool) {
	tree := origin.Breadth
	if strategy == DepthFirst {
		tree = origin.Depth
	}
	if tree == nil {
		return SpinePage{}, false
	}
	value := tree.firstClass(class)
	if value == nil {
		return SpinePage{}, false
	}
	page := *value
	page.ReadyAt = max(page.ReadyAt, originReadiness(origin))
	return page, true
}
func spineOriginHead(origin spineOrigin, strategy Strategy, class int) (SpinePage, bool) {
	if class >= 0 {
		return spineClassHead(origin, strategy, class)
	}
	var best SpinePage
	found := false
	for candidate := 0; candidate < priorityClassCount; candidate++ {
		page, ok := spineClassHead(origin, strategy, candidate)
		if !ok {
			continue
		}
		if !found || bytes.Compare(spineOrder(page, strategy == DepthFirst)[1:], spineOrder(best, strategy == DepthFirst)[1:]) < 0 {
			best = page
			found = true
		}
	}
	return best, found
}
func spineReadyKey(ready int64, origin string) []byte {
	key := make([]byte, 8+len(origin))
	binary.BigEndian.PutUint64(key, uint64(ready)^(uint64(1)<<63))
	copy(key[8:], origin)
	return key
}

// Directories contain one key per active origin/class, ordered by readiness.
// They are rebuilt from authoritative active pages, never retained URL history.
func spineReadyDirectories(view spineView, old, next spineOrigin) spineView {
	for class := -1; class < priorityClassCount; class++ {
		directory := view.ReadyOrigins
		if class >= 0 {
			directory = view.ClassOrigins[class]
		}
		if directory == nil {
			directory = radix.New()
		}
		before, had := spineOriginHead(old, BreadthFirst, class)
		after, has := spineOriginHead(next, BreadthFirst, class)
		var oldKey, newKey []byte
		if had {
			oldKey = spineReadyKey(before.ReadyAt, old.Origin)
		}
		if has {
			newKey = spineReadyKey(after.ReadyAt, next.Origin)
		}
		if !bytes.Equal(oldKey, newKey) {
			if had {
				directory, _, _ = directory.Delete(oldKey)
			}
			if has {
				directory, _, _ = directory.Insert(newKey, next.Origin)
			}
		}
		if class < 0 {
			view.ReadyOrigins = directory
		} else {
			view.ClassOrigins[class] = directory
		}
	}
	return view
}

func spinePageClass(page SpinePage) int {
	if page.Retry {
		return 2
	}
	if page.Repeated {
		return 1
	}
	return 0
}

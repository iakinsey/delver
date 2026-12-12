package repetition

// MergeSources is the existing bounded provenance policy, independent of its
// storage lookup. Explicit seeds, unavailable source evidence and the retained
// 128-source ceiling keep their existing normal-priority behavior. The caller
// owns sources; successful additions may reuse its backing array.
func MergeSources(currentOrigin string, pinned bool, sources []int64, incoming string, reference func(string) (int64, error)) (bool, []int64, error) {
	if incoming == "" {
		return true, sources, nil
	}
	if incoming == currentOrigin || pinned {
		return pinned, sources, nil
	}
	if len(sources) == 0 {
		if currentOrigin == "" {
			return true, sources, nil
		}
		id, err := reference(currentOrigin)
		if err != nil {
			return pinned, sources, err
		}
		if id == 0 {
			return true, sources, nil
		}
		sources = append(sources, id)
	}
	id, err := reference(incoming)
	if err != nil {
		return pinned, sources, err
	}
	if id == 0 {
		return true, sources, nil
	}
	for _, old := range sources {
		if id == old {
			return pinned, sources, nil
		}
	}
	if len(sources) >= 128 {
		return true, nil, nil
	}
	return pinned, append(sources, id), nil
}

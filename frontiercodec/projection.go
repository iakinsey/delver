package frontiercodec

import (
	"encoding/json"
	"errors"
)

// ProjectPrimary accepts only the owner-exported metadata format. Canonical
// identities and traversal keys are supplied by the deployed implementation,
// avoiding changes caused by a different dependency's Public Suffix List.
func ProjectPrimary(raw []byte) (Pending, error) {
	var wire struct {
		ID        int64             `json:"id"`
		Site      string            `json:"site"`
		Origin    string            `json:"http_origin"`
		Ordering  map[string][]byte `json:"ordering"`
		Candidate json.RawMessage   `json:"candidate"`
		Excluded  bool              `json:"trap_excluded"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return Pending{}, err
	}
	var c struct {
		Repeated bool   `json:"repeated"`
		State    string `json:"state"`
		Terminal int64  `json:"terminal"`
		Request  struct {
			URI        string `json:"uri"`
			Attempt    int    `json:"attempt"`
			Generation string `json:"frontier_generation"`
		} `json:"request"`
	}
	if err := json.Unmarshal(wire.Candidate, &c); err != nil {
		return Pending{}, err
	}
	if wire.ID <= 0 || wire.Site == "" || wire.Origin == "" || c.Request.URI == "" || len(wire.Ordering) == 0 {
		return Pending{}, errors.New("owner export lacks stable identities or traversal keys")
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(wire.Candidate, &payload); err != nil {
		return Pending{}, err
	}
	var request map[string]json.RawMessage
	if err := json.Unmarshal(payload["request"], &request); err != nil {
		return Pending{}, err
	}
	delete(request, "uri")
	requestRaw, err := json.Marshal(request)
	if err != nil {
		return Pending{}, err
	}
	payload["request"] = requestRaw
	metadata, err := json.Marshal(payload)
	if err != nil {
		return Pending{}, err
	}
	class := 0
	if c.Repeated {
		class++
	}
	if c.Request.Attempt > 0 {
		class += 2
	}
	return Pending{ID: wire.ID, URI: c.Request.URI, Origin: wire.Origin, Site: wire.Site, Class: class, Generation: c.Request.Generation, Queued: c.State == "pending" && c.Terminal == 0 && !wire.Excluded, Orders: wire.Ordering, Payload: metadata}, nil
}

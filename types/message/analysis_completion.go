package message

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"

	"github.com/iakinsey/delver/types"
)

const AnalysisCompletionPrefix = "analysis/completed/"

var ErrAnalysisCompletionUnavailable = errors.New("analysis completion identity unavailable")

// AnalysisCompletion contains proof of a completed delivery, never response
// content. Scope identifies the configured analysis and sink contract. Queue
// lease IDs are deliberately excluded: replay creates a different lease.
type AnalysisCompletion struct {
	Version      int    `json:"version"`
	Key          string `json:"key"`
	Scope        string `json:"scope"`
	URI          string `json:"uri"`
	EffectiveURI string `json:"effective_uri,omitempty"`
	CompletedAt  int64  `json:"completed_at,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
}

// AnalysisCompletionStore is optional; existing worker/queue interfaces and
// custom implementations need not implement replay suppression.
type AnalysisCompletionStore interface {
	AnalysisCompleted(context.Context, AnalysisCompletion) (bool, error)
	CompleteAnalysis(context.Context, AnalysisCompletion) error
}

func DecodeAnalysisCompletion(raw []byte) (c AnalysisCompletion, err error) {
	if len(raw) > 32<<10 {
		return c, errors.New("analysis completion exceeds metadata bound")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return
	}
	var extra interface{}
	if e := d.Decode(&extra); e != io.EOF {
		return c, errors.New("trailing analysis completion data")
	}
	err = c.Validate()
	if err == nil && c.CompletedAt == 0 {
		err = errors.New("analysis completion time required")
	}
	return
}

func NewAnalysisCompletion(input types.Message, scope string) (AnalysisCompletion, error) {
	var response FetcherResponse
	if (input.MessageType != types.FetcherResponseType && input.MessageType != types.CompositeAnalysisType) || json.Unmarshal(input.Message, &response) != nil {
		return AnalysisCompletion{}, errors.New("analysis completion requires response metadata")
	}
	if response.RequestID == "" && response.StoreKey == "" {
		return AnalysisCompletion{}, ErrAnalysisCompletionUnavailable
	}
	// Hash the complete serialized delivery, including pre-extracted features.
	// Queue payload bytes are stable across leases. A changed representation
	// conservatively misses the proof; it can never authorize skipping work.
	// Stream the existing payload without copying a potentially large feature map.
	h := sha256.New()
	var word [8]byte
	for _, field := range []string{scope, input.ID} {
		binary.BigEndian.PutUint64(word[:], uint64(len(field)))
		h.Write(word[:])
		h.Write([]byte(field))
	}
	binary.BigEndian.PutUint64(word[:], uint64(input.MessageType))
	h.Write(word[:])
	h.Write(input.Message)
	c := AnalysisCompletion{Version: 1, Key: hex.EncodeToString(h.Sum(nil)), Scope: scope, URI: response.URI, EffectiveURI: response.EffectiveURI}
	return c, c.Validate()
}

func (c AnalysisCompletion) Validate() error {
	for _, hash := range []string{c.Key, c.Scope} {
		raw, err := hex.DecodeString(hash)
		if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != hash {
			return errors.New("invalid analysis completion identity")
		}
	}
	if c.Version != 1 || c.CompletedAt < 0 || c.ExpiresAt < 0 || c.ExpiresAt > 0 && (c.CompletedAt == 0 || c.ExpiresAt < c.CompletedAt) {
		return errors.New("invalid analysis completion version or time")
	}
	for i, raw := range []string{c.URI, c.EffectiveURI} {
		if i == 1 && raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || len(raw) > 8192 || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("invalid analysis completion destination")
		}
	}
	return nil
}

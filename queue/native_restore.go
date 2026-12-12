package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// NativeDeliveryRestore is used only by paused administrative restoration.
// Worker Queue and OutputStore interfaces and their acknowledgments are unchanged.
type NativeDeliveryRestore interface {
	RestoreNativeDelivery(context.Context, types.Message, []types.Message, bool, bool) error
	SuppressNativeRestored(context.Context, []string) error
}

var _ NativeDeliveryRestore = (*crawlQueue)(nil)

func (s *crawlQueue) RestoreNativeDelivery(ctx context.Context, msg types.Message, outputs []types.Message, saved, failed bool) error {
	if msg.ID == "" || msg.Attempts < 0 || failed && msg.Attempts == 0 || msg.MessageType != types.FetcherRequestType || !saved && len(outputs) != 0 {
		return errors.New("invalid native delivery restoration")
	}
	fence := s.policy.WriteFence()
	if len(msg.Message) > 4<<20 {
		return errors.New("native request restore exceeds metadata bound")
	}
	outputBytes := 0
	var request message.FetcherRequest
	if err := json.Unmarshal(msg.Message, &request); err != nil || request.RequestID == "" {
		return errors.New("native delivery restoration requires the existing request identity")
	}
	for _, out := range outputs {
		outputBytes += len(out.Message)
		if outputBytes > 4<<20 {
			return errors.New("native output restore exceeds metadata bound")
		}
		if out.MessageType != types.FetcherResponseType {
			return errors.New("native fetch delivery contains unsupported outputs")
		}
	}
	if msg.LastError != "" {
		raw, _ := json.Marshal(map[string]string{"last_error": msg.LastError})
		clean, err := s.policy.SanitizePayload(raw)
		if err != nil {
			return err
		}
		var value map[string]string
		if err = json.Unmarshal(clean, &value); err != nil {
			return err
		}
		msg.LastError = value["last_error"]
	}
	var err error
	msg, err = s.normalizeMessage(msg)
	if err != nil {
		return err
	}
	outputs, err = prepareQueuedOutputs(outputs, s.content, s.policy)
	if err != nil {
		return err
	}
	refs := []string{request.URI, request.Origin, request.ScopeRoot}
	for _, out := range outputs {
		if err := s.policy.CheckPayload(out.Message); err != nil {
			return err
		}
		refs = append(refs, protection.PayloadURLs(out.Message)...)
	}
	key, err := s.key(msg)
	if err != nil {
		return err
	}
	var encodedOutputs []byte
	if saved {
		encodedOutputs, err = json.Marshal(outputs)
		if err != nil {
			return err
		}
	}
	state := "pending"
	if failed {
		state = "failed"
	}
	return s.policy.GuardMany(refs, func() error {
		return s.updateCount(ctx, 1, func(tx *badger.Txn) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fence(); err != nil {
				return err
			}
			outputKey := append([]byte("outputs\x00"), key...)
			storedOutput := false
			if old, err := tx.Get(outputKey); err == nil {
				storedOutput = true
				raw, err := old.ValueCopy(nil)
				if err != nil {
					return err
				}
				if !saved || !bytes.Equal(raw, encodedOutputs) {
					return errors.New("settle legacy delivery outputs before native restoration")
				}
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
			if old, err := tx.Get(key); err == nil {
				var record crawlRecord
				if err := old.Value(func(raw []byte) error { return json.Unmarshal(raw, &record) }); err != nil {
					return err
				}
				if record.Message.ID == msg.ID && record.State == state && record.Attempts == msg.Attempts {
					var prior, next message.FetcherRequest
					if err := json.Unmarshal(record.Message.Message, &prior); err != nil {
						return err
					}
					if err := json.Unmarshal(msg.Message, &next); err != nil {
						return err
					}
					prior.QueuedAt, next.QueuedAt = 0, 0
					a, _ := json.Marshal(prior)
					b, _ := json.Marshal(next)
					if bytes.Equal(a, b) && record.Message.LastError == msg.LastError && storedOutput == saved {
						// Keep the first committed envelope, timestamp and queue age.
						return fence()
					}
				}
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return err
			}
			if saved {
				if err := tx.Set(outputKey, encodedOutputs); err != nil {
					return err
				}
			} else if err := tx.Delete(outputKey); err != nil {
				return err
			}
			record, err := json.Marshal(crawlRecord{Message: msg, State: state, Updated: time.Now().UnixNano(), Attempts: msg.Attempts})
			if err != nil {
				return err
			}
			if err := s.setRecord(tx, key, record); err != nil {
				return err
			}
			return fence()
		})
	})
}

// SuppressNativeRestored retires an old queue input only after another durable
// owner has accepted it. Existing saved outputs must be settled first; this
// method never deletes or silently replaces them.
func (s *crawlQueue) SuppressNativeRestored(ctx context.Context, uris []string) error {
	if len(uris) < 1 || len(uris) > 128 {
		return errors.New("native queue retirement requires 1–128 URLs")
	}
	keys := make([][]byte, len(uris))
	for i, uri := range uris {
		normalized, err := crawlURI(uri)
		if err != nil {
			return err
		}
		keys[i] = []byte(s.params.CrawlID + "\x00" + normalized)
	}
	fence := s.policy.WriteFence()
	return s.policy.GuardMany(uris, func() error {
		return s.updateCount(ctx, len(uris), func(tx *badger.Txn) error {
			for _, key := range keys {
				if err := ctx.Err(); err != nil {
					return err
				}
				if _, err := tx.Get(append([]byte("outputs\x00"), key...)); err == nil {
					return errors.New("settle legacy delivery outputs before retiring the input")
				} else if !errors.Is(err, badger.ErrKeyNotFound) {
					return err
				}
				item, err := tx.Get(key)
				if errors.Is(err, badger.ErrKeyNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				var record crawlRecord
				if err := item.Value(func(raw []byte) error { return json.Unmarshal(raw, &record) }); err != nil {
					return err
				}
				if record.State == "completed" {
					continue
				}
				if record.State == "failed" {
					return fmt.Errorf("failed legacy delivery must be reconciled before native retirement")
				}
				record.State, record.Updated = "completed", time.Now().UnixNano()
				data, err := json.Marshal(record)
				if err != nil {
					return err
				}
				if err := s.setRecord(tx, key, data); err != nil {
					return err
				}
			}
			return fence()
		})
	})
}

package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

type provenanceReadCounter struct {
	Engine
	reads *atomic.Int64
}
type provenanceViewCounter struct {
	ReadView
	reads *atomic.Int64
}

func countProvenanceRead(reads *atomic.Int64, key []byte) {
	if bytes.HasPrefix(key, []byte("url/")) || bytes.HasPrefix(key, []byte("state/")) {
		reads.Add(1)
	}
}
func (e provenanceReadCounter) Get(ctx context.Context, key []byte) ([]byte, error) {
	countProvenanceRead(e.reads, key)
	return e.Engine.Get(ctx, key)
}
func (e provenanceReadCounter) ReadView(ctx context.Context) (ReadView, error) {
	v, err := e.Engine.(Snapshotter).ReadView(ctx)
	if err != nil {
		return nil, err
	}
	return provenanceViewCounter{v, e.reads}, nil
}
func (v provenanceViewCounter) Get(ctx context.Context, key []byte) ([]byte, error) {
	countProvenanceRead(v.reads, key)
	return v.ReadView.Get(ctx, key)
}

func TestCleanPurgeAndVerificationStreamProvenanceWithoutPointLookups(t *testing.T) {
	s := workerStoreFixture(t, 4, 32, 32)
	ctx := context.Background()
	for _, uri := range []string{"https://one.test/", "https://two.test/", "https://three.test/"} {
		if err := s.Admit(ctx, message.FetcherRequest{URI: uri, Origin: "https://source.test/", ScopeRoot: "https://scope.test/"}); err != nil {
			t.Fatal(err)
		}
	}
	var reads atomic.Int64
	for _, shard := range s.lab.shards {
		shard.engine = provenanceReadCounter{shard.engine, &reads}
	}
	if err := s.PurgeURLState(ctx, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyURLState(ctx, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if n := reads.Load(); n != 0 {
		t.Fatal("clean records reloaded by point lookup", n)
	}
}

func TestStreamingProvenanceRetainsLegacyEmbeddedURIValidation(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(map[bool]string{false: "consistent", true: "conflicting"}[corrupt], func(t *testing.T) {
			s := workerStoreFixture(t, 1, 8, 8)
			ctx := context.Background()
			uri := "https://one.test/"
			if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
				t.Fatal(err)
			}
			owner, record, found, err := s.lookup(ctx, uri)
			if err != nil || !found {
				t.Fatal(found, err)
			}
			err = s.lab.WithURLMutation(owner, func(e Engine) error {
				p, err := LoadPending(ctx, e, record.ID)
				if err != nil {
					return err
				}
				c := record.Candidate
				if corrupt {
					c.Request.URI = "https://conflicting.test/"
				}
				p.Payload, err = json.Marshal(c)
				if err != nil {
					return err
				}
				p.URI, p.Origin, p.Site = "", "", ""
				raw, err := json.Marshal(p)
				if err != nil {
					return err
				}
				return e.Commit(ctx, []Mutation{{Record: Record{identity("state/", record.ID), raw}}})
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, check := range []func(context.Context, func(string) bool) error{s.PurgeURLState, s.VerifyURLState} {
				err = check(ctx, func(string) bool { return false })
				if (err != nil) != corrupt {
					t.Fatal("embedded URI validation changed", corrupt, err)
				}
			}
		})
	}
}

func TestStreamingProvenanceRejectsCorruptIdentityAndGeneration(t *testing.T) {
	ctx := context.Background()
	for _, which := range []string{"identity", "generation"} {
		t.Run(which, func(t *testing.T) {
			s := workerStoreFixture(t, 1, 8, 8)
			uri := "https://one.test/"
			if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
				t.Fatal(err)
			}
			owner, record, _, err := s.lookup(ctx, uri)
			if err != nil {
				t.Fatal(err)
			}
			err = s.lab.WithURLMutation(owner, func(e Engine) error {
				raw, err := e.Get(ctx, identity("state/", record.ID))
				if err != nil {
					return err
				}
				var p Pending
				if err = json.Unmarshal(raw, &p); err != nil {
					return err
				}
				if which == "identity" {
					p.ID++
				} else {
					p.Generation = "invalid-generation"
				}
				raw, err = json.Marshal(p)
				if err != nil {
					return err
				}
				return e.Commit(ctx, []Mutation{{Record: Record{identity("state/", record.ID), raw}}})
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.PurgeURLState(ctx, func(string) bool { return false }); err == nil || errors.Is(err, context.Canceled) {
				t.Fatal("corrupt state accepted", err)
			}
			if err = s.VerifyURLState(ctx, func(string) bool { return false }); err == nil {
				t.Fatal("corrupt state verified")
			}
		})
	}
}

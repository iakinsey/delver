package frontiercodec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

type GatewayOwnerEvent struct {
	Identity    string
	Observation frontier.GatewayObservation
	Settings    trap.Settings
	At          int64
	Allowed     bool
}
type GatewayOwnerTransition struct {
	Mutations  []Mutation
	References []string
	Decision   *frontier.TrapDecision
	Replay     bool
}

// This adapter runs the retained gateway reducer with the cluster's owner.
// Exclusion and exemption remain authoritative at the site's separate owner.
// A durable decision is transferred before the delivery may publish links.
type gatewayOwnerTransaction struct {
	frontier.EvidenceTransaction
	prefix, canonical string
	allowed           bool
}

func (t gatewayOwnerTransaction) key(k string) string {
	if k == "trap/blocked/"+t.canonical {
		return t.prefix + "decision/" + t.canonical
	}
	return k
}
func (t gatewayOwnerTransaction) Exists(k []byte) error {
	if string(k) == "trap/allow/"+t.canonical {
		if t.allowed {
			return nil
		}
		return frontier.ErrEvidenceMissing
	}
	return t.EvidenceTransaction.Exists([]byte(t.key(string(k))))
}
func (t gatewayOwnerTransaction) Read(k string, v interface{}) error {
	if k == "trap/allow/"+t.canonical {
		if !t.allowed {
			return frontier.ErrEvidenceMissing
		}
		return json.Unmarshal([]byte("true"), v)
	}
	return t.EvidenceTransaction.Read(t.key(k), v)
}
func (t gatewayOwnerTransaction) Write(k string, v interface{}) error {
	return t.EvidenceTransaction.Write(t.key(k), v)
}

func PrepareGatewayOwnerEvent(ctx context.Context, reader Reader, input GatewayOwnerEvent) (GatewayOwnerTransition, error) {
	var out GatewayOwnerTransition
	if e := ctx.Err(); e != nil {
		return out, e
	}
	o := input.Observation
	if reader == nil || input.Identity == "" || len(input.Identity) > 512 || input.At <= 0 || len(o.ID) != 64 || o.Site == "" || site.Key(site.HTTPURL(o.Site)) != o.Site || len(o.Destination) > 1<<20 {
		return out, errors.New("bounded gateway event required")
	}
	digestBytes, err := hex.DecodeString(o.ID)
	target, parseErr := url.Parse(o.Destination)
	if err != nil || len(digestBytes) != 32 || parseErr != nil || target.User != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return out, errors.New("credential-free gateway destination and exact digest required")
	}
	if e := input.Settings.Validate(); e != nil {
		return out, e
	}
	if !input.Settings.Enabled {
		return out, nil
	}
	payload, e := json.Marshal(struct {
		Identity    string
		Observation frontier.GatewayObservation
		Settings    trap.Settings
	}{input.Identity, o, input.Settings})
	if e != nil {
		return out, e
	}
	digest := familyHash(payload)
	prefix := "native/gateway-owner/" + o.ID + "/"
	receipt := []byte(prefix + "receipt/" + familyHash([]byte(input.Identity+"\x00"+o.Site+"\x00"+TrapOwnerEpoch(input.Settings))))
	type receiptValue struct {
		URI, Destination string
		Digest           string
		Decision         *frontier.TrapDecision
	}
	if raw, e := reader.Get(ctx, receipt); e == nil {
		var saved receiptValue
		if e = json.Unmarshal(raw, &saved); e != nil {
			return out, e
		}
		if saved.Digest != digest {
			return out, errors.New("gateway replay changed payload")
		}
		out.Decision = saved.Decision
		out.Replay = true
		return out, nil
	} else if !errors.Is(e, ErrNotFound) {
		return out, e
	}
	tx := newEvidenceTransaction(ctx, evidenceReaderEngine{reader}, digest)
	adapter := gatewayOwnerTransaction{EvidenceTransaction: tx, prefix: prefix, canonical: o.Site, allowed: input.Allowed}
	analyzer := frontier.EvidenceAnalyzer{Traps: &input.Settings, TrapClock: func() time.Time { return time.Unix(0, input.At) }}
	blocked, e := analyzer.ObserveGateway(adapter, o)
	if e != nil {
		return out, e
	}
	if blocked {
		var decision frontier.TrapDecision
		if e = adapter.Read("trap/blocked/"+o.Site, &decision); e != nil {
			return out, e
		}
		var cluster frontier.GatewayCluster
		if e = adapter.Read("trap/gateway/"+o.ID, &cluster); e != nil {
			return out, e
		}
		decision.Gateway = &cluster
		out.Decision = &decision
	}
	if e = tx.Seal(); e != nil {
		return out, e
	}
	saved, e := json.Marshal(receiptValue{site.HTTPURL(o.Site), o.Destination, digest, out.Decision})
	if e != nil {
		return out, e
	}
	if e = tx.buffer.Commit(ctx, []Mutation{{Record: Record{receipt, saved}}}); e != nil {
		return out, e
	}
	for _, row := range tx.buffer.writes {
		out.Mutations = append(out.Mutations, row)
	}
	// Reuse the existing decision outbox and bounded transfer worker. Its
	// ownership key is a 96-bit scheduling identity; the full cluster digest
	// remains in every record and decision for exact replay verification.
	if out.Decision != nil {
		effects := TrapOwnerEffects{Locations: []string{site.HTTPURL(o.Site)}, Decisions: []TrapOwnerDecision{{URI: site.HTTPURL(o.Site), Decision: *out.Decision}}}
		raw, e := json.Marshal(effects)
		if e != nil {
			return out, e
		}
		out.Mutations = append(out.Mutations, Mutation{Record: Record{[]byte(fmt.Sprintf("native/trap-owner-effects/%s/%s/0000", GatewayOwnerID(o.ID), familyHash(payload))), raw}})
	}
	refs := newEvidenceReferences([]string{site.HTTPURL(o.Site), o.Destination})
	for _, row := range out.Mutations {
		if e := refs.visit(row); e != nil {
			return GatewayOwnerTransition{}, e
		}
	}
	out.References = refs.sorted()
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	if len(out.Mutations) > 128 {
		return GatewayOwnerTransition{}, errors.New("gateway event exceeds transaction budget")
	}
	return out, nil
}

func GatewayOwnerID(id string) string { return familyHash([]byte("gateway-owner\x00" + id))[:24] }

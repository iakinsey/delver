// frontier-replay prepares isolated experiments. It does not contact crawled
// destinations, open production resources, or run a crawler.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/recovery"
	"github.com/iakinsey/delver/types/message"
)

func main() {
	mode := flag.String("mode", "prepare-policy", "prepare-policy or recover-deliveries")
	frontierPath := flag.String("frontier", "", "isolated frontier directory")
	queuePath := flag.String("queue", "", "isolated request queue directory")
	frontierParameters := flag.String("frontier-parameters", "", "original captured frontier parameters")
	queueParameters := flag.String("queue-parameters", "", "original captured queue parameters")
	requestsPath := flag.String("requests", "", "captured outstanding requests")
	policyDB := flag.String("policy-database", "", "prepared isolated protection database")
	pendingCopy := flag.String("pending-recovery-copy", "", "optional imported report copy still awaiting physical cleanup")
	path := flag.String("policy-output", "", "new isolated policy database")
	configuration := flag.String("configuration", "", "captured protection configuration")
	destinations := flag.String("destinations", "", "verified recovery policy")
	flag.Parse()
	var state protection.State
	var policy protection.RecoveryPolicy
	read := func(path string, value interface{}) error {
		b, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		return json.Unmarshal(b, value)
	}
	if *mode == "refresh-policy" {
		err := read(*destinations, &policy)
		var p *protection.Policy
		if err == nil {
			p, err = protection.Open(*policyDB)
		}
		var digest string
		if err == nil {
			err = p.RefreshReplayDestinations(policy)
			digest = p.RecoveryPolicy().Digest
			if ce := p.Close(); err == nil {
				err = ce
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"refreshed": true, "source_policy": policy.Digest, "active_policy": digest, "physical_cleanup": "pending; not claimed complete"})
		return
	}
	if *mode == "recover-deliveries" || *mode == "inspect-deliveries" {
		var fp frontier.StoreParams
		var qp queue.CrawlQueueParams
		var requests []message.FetcherRequest
		var err error
		if *mode == "recover-deliveries" {
			err = read(*frontierParameters, &fp)
		}
		if err == nil {
			err = read(*queueParameters, &qp)
		}
		if err == nil {
			err = read(*requestsPath, &requests)
		}
		if *mode == "inspect-deliveries" && err == nil {
			var counts map[string]int
			counts, err = recovery.InspectReplayDeliveries(*queuePath, qp.CrawlID, requests)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"verified": true, "requests": len(requests), "states": counts})
			return
		}
		var count int
		if err == nil {
			var p *protection.Policy
			p, err = protection.Open(*policyDB)
			if err == nil {
				count, err = recovery.RecoverIsolatedDeliveries(context.Background(), *frontierPath, *queuePath, fp, qp, p, requests)
				if ce := p.Close(); err == nil {
					err = ce
				}
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"recovered": count, "scope": "clone-only synthetic refetch; source IDs/generations retained except recovered request identities"})
		return
	}
	if *mode != "prepare-policy" {
		fmt.Fprintln(os.Stderr, "unknown mode")
		os.Exit(2)
	}
	err := read(*configuration, &state)
	if err == nil {
		err = read(*destinations, &policy)
	}
	if err == nil {
		err = protection.CreateReplayPolicy(*path, state, policy)
	}
	if err == nil && *pendingCopy != "" {
		var copy protection.RecoveryCopy
		err = read(*pendingCopy, &copy)
		if err == nil {
			var p *protection.Policy
			p, err = protection.Open(*path)
			if err == nil {
				err = p.RegisterRecovery(p.Configuration().Revision, copy)
				if ce := p.Close(); err == nil {
					err = ce
				}
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"prepared": true, "destination_digest": policy.Digest, "scope": "isolated enforcement; no production operations imported"})
}

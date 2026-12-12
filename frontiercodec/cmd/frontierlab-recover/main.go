// frontierlab-recover rebinds captured unfinished deliveries in an isolated
// native clone. It never starts workers or contacts captured destinations.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/iakinsey/delver/frontier"
	lab "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/recovery"
	"github.com/iakinsey/delver/types/message"
)

func read(path string, v interface{}) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func isolated(path string) (string, error) {
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(p, "/var/lib/delver-experiments/") {
		return "", errors.New("existing isolated experiment path required")
	}
	return p, nil
}

func run() (err error) {
	path := flag.String("frontier", "", "prepared isolated native frontier")
	evidencePath := flag.String("evidence", "", "prepared isolated evidence owner")
	queuePath := flag.String("queue", "", "captured isolated request queue")
	policyPath := flag.String("policy", "", "isolated protection database")
	fpPath := flag.String("frontier-parameters", "", "original captured frontier parameters")
	qpPath := flag.String("queue-parameters", "", "original captured queue parameters")
	requestsPath := flag.String("requests", "", "captured outstanding deliveries")
	flag.Parse()
	paths := []*string{path, evidencePath, queuePath, policyPath}
	for _, p := range paths {
		*p, err = isolated(*p)
		if err != nil {
			return err
		}
	}
	var fp frontier.StoreParams
	var qp queue.CrawlQueueParams
	var requests []message.FetcherRequest
	for _, input := range []struct {
		path  string
		value interface{}
	}{{*fpPath, &fp}, {*qpPath, &qp}, {*requestsPath, &requests}} {
		if err = read(input.path, input.value); err != nil {
			return err
		}
	}
	p, err := protection.Open(*policyPath)
	if err != nil {
		return err
	}
	defer func() {
		if e := p.Close(); err == nil {
			err = e
		}
	}()
	eligible := requests[:0]
	for _, request := range requests {
		if e := p.Check(request.URI); e != nil {
			if errors.Is(e, protection.ErrBlocked) {
				continue
			}
			return e
		}
		eligible = append(eligible, request)
	}
	// Source parameters remain unchanged for the helper's source/target fence.
	evidenceParams := fp
	evidenceParams.Path, evidenceParams.CacheBudgetMB = *evidencePath, 32
	evidence, err := frontier.OpenStore(evidenceParams)
	if err != nil {
		return err
	}
	evidence.SetProtection(p)
	native, err := lab.Open(*path)
	if err != nil {
		evidence.Close()
		return err
	}
	if err = native.PrepareCapturedDispatchedIndex(context.Background(), eligible); err != nil {
		native.Close()
		evidence.Close()
		return err
	}
	store, err := lab.NewWorkerStore(context.Background(), native, fp, p, evidence)
	if err != nil {
		native.Close()
		evidence.Close()
		return err
	}
	defer func() {
		if e := store.Close(); err == nil {
			err = e
		}
	}()
	// A timed-out experimental startup can leave a recoverable preallocated WAL
	// tail. Let the ordinary queue owner recover and close it before the helper's
	// read-only inventory. Never truncate database files through the tool.
	ownedQueue := qp
	ownedQueue.Path = *queuePath
	settled, err := queue.NewCrawlQueue(ownedQueue)
	if err != nil {
		return err
	}
	settled.(interface{ SetProtection(*protection.Policy) }).SetProtection(p)
	if err = settled.(interface{ Close() error }).Close(); err != nil {
		return err
	}
	count, err := recovery.RecoverIsolatedDeliveries(context.Background(), *path, *queuePath, fp, qp, p, eligible, store)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{"recovered": count, "scope": "clone-only; fresh request identities, retained frontier generations; no fetches"})
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// This runs with the supervisor closed, before importing any primary page.
// Reading durable downstream receipts settles fetch outcomes only. The files,
// objects and queue acknowledgments remain owned by their ordinary workers.
func reconcileOriginDeliveries(ctx context.Context, root string, app config.Application, source *frontier.MigrationSource) error {
	visit := func(m types.Message) error {
		var response message.FetcherResponse
		if err := json.Unmarshal(m.Message, &response); err != nil {
			return err
		}
		if response.URI == "" || response.RequestID == "" {
			return fmt.Errorf("durable fetch response lacks request identity")
		}
		return source.ReconcileOutcome(ctx, response)
	}
	for _, resource := range app.Resources {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case resource.Type == "file_queue" && (resource.Name == "fetched" || resource.Name == "analyzed"):
			var params queue.FileQueueParams
			if err := json.Unmarshal(resource.Parameters, &params); err != nil {
				return err
			}
			if err := ownedContentPath(root, params.Path); err != nil {
				return err
			}
			if _, err := os.Stat(params.Path); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			if err := visitOriginResponseFiles(ctx, params.Path, visit); err != nil {
				return err
			}
		case resource.Type == "crawl_queue" && resource.Name == "legacy_requests":
			var params queue.CrawlQueueParams
			if err := json.Unmarshal(resource.Parameters, &params); err != nil {
				return err
			}
			if err := ownedContentPath(root, params.Path); err != nil {
				return err
			}
			if _, err := os.Stat(filepath.Join(params.Path, "MANIFEST")); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			if err := visitOriginResponseOutbox(ctx, params, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

func visitOriginResponseFiles(ctx context.Context, path string, visit func(types.Message) error) error {
	f, err := os.OpenFile(filepath.Join(path, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("response queue is active: %w", err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return queue.WalkStoredFiles(ctx, path, func(file string, _ os.FileInfo) error {
		raw, err := readContentFile(file)
		if err != nil {
			return err
		}
		if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
			var outputs []types.Message
			if err = json.Unmarshal(raw, &outputs); err != nil {
				return err
			}
			for _, m := range outputs {
				if err = visit(m); err != nil {
					return err
				}
			}
			return nil
		}
		var m types.Message
		if err = json.Unmarshal(raw, &m); err != nil {
			return err
		}
		return visit(m)
	})
}

func visitOriginResponseOutbox(ctx context.Context, params queue.CrawlQueueParams, visit func(types.Message) error) (err error) {
	q, err := queue.NewCrawlQueue(params)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, q.(interface{ Close() error }).Close()) }()
	reader := q.(queue.ContentMaintenance)
	var after []byte
	for {
		rows, next, done, err := reader.ReadStoredContent(ctx, after)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !bytes.HasPrefix(row.Key, []byte("outputs\x00"+params.CrawlID+"\x00")) {
				continue
			}
			var outputs []types.Message
			if err = json.Unmarshal(row.Value, &outputs); err != nil {
				return err
			}
			for _, m := range outputs {
				if err = visit(m); err != nil {
					return err
				}
			}
		}
		if done {
			return nil
		}
		after = next
	}
}

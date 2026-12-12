package application

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMaintenanceOwnerDoesNotResumeOrRewriteCrawlIntent(t *testing.T) {
	original, cid, rid := maintenanceFixture(t)
	original.mu.Lock()
	record := original.records[cid]
	record.Runs[0].Desired = "running"
	record.Runs[0].State = "failed"
	require.NoError(t, original.saveLocked())
	before, e := json.Marshal(record.Definition)
	require.NoError(t, e)
	options := original.options
	original.mu.Unlock()
	require.NoError(t, original.Close())
	options.MaintenanceOnly = true
	owner, e := NewWorkspace(context.Background(), options)
	require.NoError(t, e)
	defer owner.Close()
	require.Nil(t, owner.slots[cid].supervisor)
	time.Sleep(250 * time.Millisecond)
	require.Nil(t, owner.slots[cid].supervisor)
	owner.mu.Lock()
	defer owner.mu.Unlock()
	after, e := json.Marshal(owner.records[cid].Definition)
	require.NoError(t, e)
	require.Equal(t, before, after)
	run := owner.records[cid].Runs[0]
	require.Equal(t, rid, run.ID)
	require.Equal(t, "failed", run.State)
	require.Equal(t, "running", run.Desired)
}

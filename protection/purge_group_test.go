package protection

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSharedPurgeContextCancelsWhenAnySourceIsDisabledAndReleasesRegistrations(t *testing.T) {
	p, e := Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	entriesA, e := ParseList("blocked-a.test")
	require.NoError(t, e)
	entriesB, e := ParseList("blocked-b.test")
	require.NoError(t, e)
	a := List{ID: "a", Name: "A", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entriesA, Version: entryVersion(entriesA)}
	b := List{ID: "b", Name: "B", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entriesB, Version: entryVersion(entriesB)}
	require.NoError(t, p.Activate(p.Configuration().Revision, []List{a}, nil, a))
	require.NoError(t, p.Activate(p.Configuration().Revision, []List{a, b}, nil, b))
	pending := p.Pending()
	require.Len(t, pending, 2)
	ids := []string{pending[0].ID, pending[1].ID}
	ctx, finish, e := p.PurgeGroupContext(context.Background(), ids)
	require.NoError(t, e)
	_, _, e = p.PurgeContext(context.Background(), ids[1])
	require.Error(t, e, "a member cannot have a second physical writer")
	a.Enabled = false
	require.NoError(t, p.Update(p.Configuration().Revision, []List{a, b}, nil))
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("source cancellation did not stop the shared scan")
	}
	require.NoError(t, p.Check("http://blocked-a.test/"))
	require.ErrorIs(t, p.Check("http://blocked-b.test/"), ErrBlocked)
	finish()
	finish()
	for _, i := range p.Pending() {
		ctx, finish, e := p.PurgeContext(context.Background(), i.ID)
		require.NoError(t, e)
		require.NoError(t, ctx.Err())
		finish()
	}
	require.Empty(t, p.purgeCancels)
	_, _, e = p.PurgeGroupContext(context.Background(), []string{ids[0], ids[0]})
	require.Error(t, e)
	_, _, e = p.PurgeContext(context.Background(), "")
	require.ErrorIs(t, e, ErrCancelled)
}

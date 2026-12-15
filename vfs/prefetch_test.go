package vfs

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/require"
)

type pagedFS struct {
	fs.Fs
	features fs.Features
}

func (f *pagedFS) Features() *fs.Features { return &f.features }
func (f *pagedFS) List(context.Context, string) (fs.DirEntries, error) {
	panic("unexpected full listing")
}

func TestPrefetchBudget(t *testing.T) {
	_, v, d, _ := dirCreate(t)
	f := &pagedFS{Fs: d.f}
	d.f = f
	d.entry = fs.NewDir("dir", t1)
	// Unknown count and no streaming implementation: skip without listing.
	require.NoError(t, v.Prefetch(t.Context(), []string{"dir"}, 2))
	require.True(t, d.read.IsZero())
	calls := 0
	f.features.ListP = func(ctx context.Context, path string, cb fs.ListRCallback) error {
		for i := 0; i < 100; i++ {
			calls++
			if err := cb(fs.DirEntries{fs.NewDir("dir/child", t1)}); err != nil {
				return err
			}
		}
		return nil
	}
	rows, err := v.PrefetchListings(t.Context(), []string{"dir"}, 2)
	require.NoError(t, err)
	require.Nil(t, rows[0])
	require.Equal(t, 3, calls)
	require.True(t, d.read.IsZero())
	require.Empty(t, d.items)
	ctx, cancel := context.WithCancel(t.Context())
	f.features.ListP = func(listCtx context.Context, path string, cb fs.ListRCallback) error {
		cancel()
		<-listCtx.Done()
		return cb(fs.DirEntries{fs.NewDir("dir/child", t1)})
	}
	require.ErrorIs(t, v.Prefetch(ctx, []string{"dir"}, 2), context.Canceled)
	require.True(t, d.read.IsZero())
	f.features.ListP = func(ctx context.Context, path string, cb fs.ListRCallback) error {
		return cb(fs.DirEntries{fs.NewDir("dir/child", t1)})
	}
	rows, err = v.PrefetchListings(t.Context(), []string{"dir", "missing"}, 2)
	require.NoError(t, err)
	require.Nil(t, rows[1])
	require.Len(t, rows[0], 1)
	require.Equal(t, d.items["child"], rows[0][0])
	rows, err = v.PrefetchListings(t.Context(), []string{"dir"}, 2)
	require.NoError(t, err)
	require.Nil(t, rows[0], "warm folders should not refresh persistent timestamps")
}

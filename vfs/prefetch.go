package vfs

import (
	"context"
	"errors"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/list"
	"golang.org/x/sync/errgroup"
)

// boundedFS keeps DirSorted's normal filtering and sorting, but interrupts
// streaming backends before they collect a whole large directory.
type boundedFS struct {
	fs.Fs
	limit int
}

func (f boundedFS) List(ctx context.Context, path string) (fs.DirEntries, error) {
	if bounded, ok := f.Fs.(fs.BoundedLister); ok {
		return bounded.ListBounded(ctx, path, f.limit)
	}
	var entries fs.DirEntries
	if pages := f.Features().ListP; pages != nil {
		err := pages(ctx, path, func(batch fs.DirEntries) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(entries)+len(batch) > f.limit {
				return fs.ErrorListLimit
			}
			entries = append(entries, batch...)
			return nil
		})
		return entries, err
	}
	// The parent advertised a small count. Reject stale estimates too.
	entries, err := f.Fs.List(ctx, path)
	if err == nil && len(entries) > f.limit {
		return nil, fs.ErrorListLimit
	}
	return entries, err
}

// Prefetch warms already-discovered directories, sharing one cancellation
// scope so backends can batch requests. Only complete listings enter the cache.
func (v *VFS) Prefetch(ctx context.Context, paths []string, limit int) error {
	batch, cancel := context.WithCancel(v.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	var group errgroup.Group
	group.SetLimit(3)
	for _, path := range paths {
		group.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			d := v.root.cachedDir(path)
			if d == nil || !d.mu.TryLock() {
				return nil
			}
			defer d.mu.Unlock()
			if _, stale := d._age(time.Now()); !stale || d.path != path {
				return nil
			}
			count := d.entry.Items()
			_, bounded := d.f.(fs.BoundedLister)
			if count > int64(limit) || (count < 0 && !bounded && d.f.Features().ListP == nil) {
				return nil
			}
			if err := batch.Err(); err != nil {
				return err
			}
			entries, err := list.DirSorted(batch, boundedFS{d.f, limit}, false, d.path)
			if errors.Is(err, fs.ErrorListLimit) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := batch.Err(); err != nil {
				return err
			}
			return d._cacheListing(entries)
		})
	}
	return group.Wait()
}

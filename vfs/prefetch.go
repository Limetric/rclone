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
	_, err := v.PrefetchListings(ctx, paths, limit)
	return err
}

// PrefetchListings returns the nodes installed by each successful read, in
// input order. A skipped or failed read has a nil slice, distinct from an
// empty directory. Nodes remain live, as with ReadDirAll.
func (v *VFS) PrefetchListings(ctx context.Context, paths []string, limit int) ([]Nodes, error) {
	rows := make([]Nodes, len(paths))
	batch, cancel := context.WithCancel(v.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	var group errgroup.Group
	// Only increase fan-out when the backend coalesces the reads.
	concurrency := 3
	if batcher, ok := v.f.(interface{ ListingBatchSize() int }); ok {
		concurrency = max(concurrency, min(batcher.ListingBatchSize(), 8))
	}
	group.SetLimit(concurrency)
	for i, path := range paths {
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
			if err := d._cacheListing(entries); err != nil {
				return err
			}
			// Include pending writes, but never export a partial directory.
			if len(d.items) <= limit {
				rows[i] = make(Nodes, 0, len(d.items))
				for _, item := range d.items {
					rows[i] = append(rows[i], item)
				}
			}
			return nil
		})
	}
	return rows, group.Wait()
}

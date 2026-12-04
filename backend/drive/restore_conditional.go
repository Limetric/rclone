package drive

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	rfs "github.com/rclone/rclone/fs"
)

// CheckRestoreDestination validates a Finder Put Back receipt and the current
// contents of its original parent. Drive itself allows duplicate names.
func (f *Fs) CheckRestoreDestination(ctx context.Context, remote, id string, revision int64) (*Object, error) {
	if id == "" || isShortcutID(id) || remote == "" || path.Clean(remote) != remote || strings.HasPrefix(remote, "/") ||
		remote == ".." || strings.HasPrefix(remote, "../") || revision <= 0 || f.opt.TrashedOnly {
		return nil, errors.New("invalid Drive restore destination")
	}
	dir, leaf := path.Split(remote)
	dir = strings.TrimSuffix(dir, "/")
	parent, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	info, err := f.getFile(ctx, id, f.getFileFields(ctx))
	if err != nil {
		return nil, err
	}
	if info.Id != id || info.Version != revision || !info.Trashed || !info.ExplicitlyTrashed ||
		info.Md5Checksum == "" || len(info.Parents) != 1 || info.Parents[0] != parent ||
		f.opt.Enc.ToStandardName(info.Name) != leaf {
		return nil, errors.New("trashed Drive file changed since it was observed")
	}
	err = f.ListP(ctx, dir, func(entries rfs.DirEntries) error {
		for _, entry := range entries {
			if strings.ToUpper(path.Base(entry.Remote())) == strings.ToUpper(leaf) {
				return fs.ErrExist
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	object, err := f.newRegularObject(ctx, remote, info)
	if err != nil {
		return nil, err
	}
	return object.(*Object), nil
}

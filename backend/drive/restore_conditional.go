package drive

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"

	rfs "github.com/rclone/rclone/fs"
	drive_v2 "google.golang.org/api/drive/v2"
	"google.golang.org/api/googleapi"
)

// ObservedFile supports metadata changes guarded by a Drive revision.
type ObservedFile interface {
	rfs.Object
	ID() string
	Revision() int64
	MoveIfUnchanged(context.Context, string, string, int64) (int64, error)
	TrashIfUnchanged(context.Context, int64) (bool, error)
	conditionalSnapshot(context.Context) (*drive_v2.Service, string, error)
	base() *baseObject
}

func (o *baseObject) base() *baseObject { return o }
func (o *linkObject) Revision() int64   { return o.version }
func (o *linkObject) conditionalSnapshot(ctx context.Context) (*drive_v2.Service, string, error) {
	return o.metadataSnapshot(ctx, o.version)
}

func (o *linkObject) TrashIfUnchanged(ctx context.Context, revision int64) (bool, error) {
	return o.trashMetadata(ctx, revision, &o.version)
}

func (o *linkObject) MoveIfUnchanged(ctx context.Context, remote, parentID string, revision int64) (int64, error) {
	return o.moveMetadata(ctx, remote, parentID, revision, o.version, o.remote[len(o.remote)-o.extLen:])
}

// ExplicitTrashState reads the visibility and revision of a previously known
// file ID without resolving its former path, which another file may occupy.
func (f *Fs) ExplicitTrashState(ctx context.Context, id string) (trashed bool, revision int64, err error) {
	if id == "" || isShortcutID(id) {
		return false, 0, errors.New("invalid Drive Trash identity")
	}
	info, err := f.getFile(ctx, id, "id,version,trashed,explicitlyTrashed")
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound {
		return false, 0, rfs.ErrorObjectNotFound
	}
	if err != nil {
		return false, 0, err
	}
	if info.Id != id || info.Version <= 0 {
		return false, 0, errors.New("Drive did not confirm the requested identity")
	}
	return info.Trashed && info.ExplicitlyTrashed, info.Version, nil
}

// CheckRestoreDestination validates a Finder Put Back receipt and the current
// contents of its original parent. Drive itself allows duplicate names.
func (f *Fs) CheckRestoreDestination(ctx context.Context, remote, id string, revision int64) (ObservedFile, error) {
	o, err := f.TrashedObject(ctx, remote, id)
	if err != nil {
		return nil, err
	}
	if o.Revision() != revision {
		return nil, errors.New("trashed Drive file revision changed")
	}
	dir, leaf := path.Split(remote)
	if _, err := f.checkDestinationName(ctx, strings.TrimSuffix(dir, "/"), leaf, "", 0); err != nil {
		return nil, err
	}
	return o, nil
}

// TrashedRevision reads the explicitly trashed original by ID, even when
// another file now occupies its former name.
func (f *Fs) TrashedRevision(ctx context.Context, remote, id string) (int64, error) {
	o, err := f.TrashedObject(ctx, remote, id)
	if err != nil {
		return 0, err
	}
	return o.Revision(), nil
}

// TrashedObject verifies that the file is explicitly trashed at its original parent and name.
func (f *Fs) TrashedObject(ctx context.Context, remote, id string) (ObservedFile, error) {
	if id == "" || isShortcutID(id) || remote == "" || path.Clean(remote) != remote || strings.HasPrefix(remote, "/") ||
		remote == "." || strings.ContainsRune(remote, 0) || remote == ".." || strings.HasPrefix(remote, "../") || f.opt.TrashedOnly {
		return nil, errors.New("invalid Drive restore destination")
	}
	dir, _ := path.Split(remote)
	dir = strings.TrimSuffix(dir, "/")
	parent, err := f.dirCache.FindDir(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	info, err := f.getFile(ctx, id, f.getFileFields(ctx))
	if err != nil {
		return nil, err
	}
	if info.Id != id || info.Version <= 0 || !info.Trashed || !info.ExplicitlyTrashed ||
		info.MimeType == shortcutMimeType || info.MimeType == driveFolderType || len(info.Parents) != 1 || info.Parents[0] != parent {
		return nil, errors.New("trashed Drive file changed since it was observed")
	}
	object, err := f.newObjectWithInfo(ctx, path.Join(dir, f.opt.Enc.ToStandardName(info.Name)), info)
	if err != nil {
		return nil, err
	}
	file, ok := object.(ObservedFile)
	if !ok || file.Remote() != remote {
		return nil, errors.New("trashed Drive name or type changed")
	}
	return file, nil
}

// checkDestinationName reports whether the expected revision is visible and rejects competing names.
func (f *Fs) checkDestinationName(ctx context.Context, dir, leaf, expectedID string, revision int64) (bool, error) {
	found := false
	key := strings.ToUpper(leaf)
	err := f.ListP(ctx, dir, func(entries rfs.DirEntries) error {
		for _, entry := range entries {
			if strings.ToUpper(path.Base(entry.Remote())) != key {
				continue
			}
			if file, ok := entry.(ObservedFile); ok && file.ID() == expectedID {
				found = file.Revision() == revision
				continue
			}
			return fs.ErrExist
		}
		return nil
	})
	return found, err
}

// RestoreIfUnchanged returns the revision created by the untrash request, even
// if verification subsequently fails. It identifies the revision this request
// restored when the caller records the outcome for recovery.
func (f *Fs) RestoreIfUnchanged(ctx context.Context, remote, id string, revision int64) (int64, error) {
	o, err := f.CheckRestoreDestination(ctx, remote, id, revision)
	if err != nil {
		return 0, err
	}
	svc, tag, err := o.conditionalSnapshot(ctx)
	if err != nil {
		return 0, err
	}
	if tag == "" {
		return 0, errors.New("trashed Drive file revision could not be verified")
	}
	call := svc.Files.Untrash(id).SupportsAllDrives(true).Fields("id,version,labels/trashed").Context(ctx)
	o.base().addResourceKey(call.Header())
	call.Header().Set("If-Match", tag)
	after, err := call.Do()
	if err != nil {
		return 0, err
	}
	if after.Id != id || after.Version <= revision || after.Labels == nil || after.Labels.Trashed {
		return 0, errors.New("Drive did not confirm the restored file revision")
	}
	return after.Version, o.base().confirmRestore(ctx, after.Version)
}

// RestoreCollision describes a collision discovered after Drive accepted Put
// Back. A zero TrashRevision means that the restored file changed before the
// conditional rollback, leaving both files for the user to resolve in Drive.
type RestoreCollision struct {
	TrashRevision int64
}

func (e *RestoreCollision) Error() string {
	return "Drive restore destination contains a competing file"
}
func (e *RestoreCollision) Unwrap() error { return fs.ErrExist }

func (o *baseObject) confirmRestore(ctx context.Context, revision int64) error {
	dir, leaf := path.Split(o.remote)
	found, err := o.fs.checkDestinationName(ctx, strings.TrimSuffix(dir, "/"), leaf, o.id, revision)
	if errors.Is(err, fs.ErrExist) {
		// Drive does not enforce name uniqueness. Roll back only the version
		// returned by Untrash, leaving concurrent edits to either file intact.
		restoredVersion := revision
		reverted, undoErr := o.trashMetadata(ctx, revision, &restoredVersion)
		if undoErr != nil {
			return undoErr
		}
		if !reverted {
			return &RestoreCollision{}
		}
		return &RestoreCollision{TrashRevision: restoredVersion}
	}
	if err != nil {
		return err
	}
	if !found {
		return errors.New("restored Drive revision is missing from its original parent")
	}
	return nil
}

// DeleteTrashedIfUnchanged permanently removes only an explicitly trashed
// regular file. The strong tag comes from the same revision Finder observed.
func (f *Fs) DeleteTrashedIfUnchanged(ctx context.Context, remote, id string, revision int64) (bool, error) {
	o, err := f.TrashedObject(ctx, remote, id)
	if err != nil {
		return false, err
	}
	if revision <= 0 || o.Revision() != revision {
		return false, nil
	}
	svc, tag, err := o.conditionalSnapshot(ctx)
	if err != nil || tag == "" {
		return false, err
	}
	call := svc.Files.Delete(id).SupportsAllDrives(true).Context(ctx)
	o.base().addResourceKey(call.Header())
	call.Header().Set("If-Match", tag)
	err = call.Do()
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusPreconditionFailed {
		return false, nil
	}
	return err == nil, err
}

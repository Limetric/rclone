package drive

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	drivev2 "google.golang.org/api/drive/v2"
)

// MoveIfUnchanged changes the title and parent of one observed regular file.
// Drive permits duplicate names. A nonzero revision means the patch was
// accepted, including when a subsequent listing discovers a competing file.
func (o *Object) MoveIfUnchanged(ctx context.Context, remote, parentID string, revision int64) (int64, error) {
	if o.md5sum == "" {
		return 0, errors.New("Drive move requires a regular file")
	}
	return o.baseObject.moveMetadata(ctx, remote, parentID, revision, o.version, "")
}

func (o *baseObject) moveMetadata(ctx context.Context, remote, parentID string, revision, observed int64, suffix string) (int64, error) {
	if observed != revision || revision <= 0 || o.id == "" || len(o.parents) != 1 || o.parents[0] == "" ||
		o.fs.opt.TrashedOnly || isShortcutID(parentID) {
		return 0, errors.New("Drive move requires a known file revision and parent")
	}
	if !fs.ValidPath(remote) || remote == "." || strings.ContainsRune(remote, 0) {
		return 0, errors.New("invalid Drive move destination")
	}
	leaf, parent, err := o.fs.dirCache.FindPath(ctx, remote, false)
	if err != nil {
		return 0, err
	}
	// Finder represents the configured drive root with a synthetic identifier.
	// Resolve it inside this filesystem without accepting an unbound subfolder.
	if parentID == "" && !strings.Contains(remote, "/") {
		parentID, err = o.fs.dirCache.RootID(ctx, false)
		if err != nil {
			return 0, err
		}
	}
	if parent != parentID || parent == "" || isShortcutID(parent) {
		return 0, errors.New("Drive move destination parent changed")
	}
	dir, _ := path.Split(remote)
	dir = strings.TrimSuffix(dir, "/")
	nativeName, ok := strings.CutSuffix(leaf, suffix)
	if !ok || nativeName == "" {
		return 0, errors.New("keep the Google document shortcut extension when renaming it")
	}
	if _, err := o.fs.checkDestinationName(ctx, dir, leaf, o.id, revision); err != nil {
		return 0, err
	}
	svc, tag, err := o.metadataSnapshot(ctx, observed)
	if err != nil {
		return 0, err
	}
	if tag == "" {
		return 0, errors.New("Drive move source revision changed")
	}
	title := o.fs.opt.Enc.FromStandardName(nativeName)
	call := svc.Files.Patch(o.id, &drivev2.File{Title: title}).SupportsAllDrives(true).
		Fields("id,title,parents/id,version").Context(ctx)
	if o.parents[0] != parent {
		call.AddParents(parent).RemoveParents(o.parents[0])
	}
	o.addResourceKey(call.Header())
	call.Header().Set("If-Match", tag)
	after, err := call.Do()
	if err != nil {
		return 0, err
	}
	if after.Id != o.id || after.Title != title || after.Version <= revision ||
		len(after.Parents) != 1 || after.Parents[0] == nil || after.Parents[0].Id != parent {
		return 0, errors.New("Drive did not confirm the requested move")
	}
	found, err := o.fs.checkDestinationName(ctx, dir, leaf, o.id, after.Version)
	if err == nil && !found {
		err = errors.New("moved Drive revision missing at destination")
	}
	return after.Version, err
}

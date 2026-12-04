package smb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/cloudsoda/go-smb2"
	"github.com/rclone/rclone/fs"
)

// ErrMoveSourceChanged means the server opened a different file or revision.
var ErrMoveSourceChanged = errors.New("SMB move source changed")

// MoveObservation identifies a listed regular file on its share and the change
// time that Finder observed. Some servers omit the reference number or creation
// time. Their entries cannot support a guarded move.
func (o *Object) MoveObservation() (string, int64) {
	st, _ := o.statResult.(*smb2.FileStat)
	share, _ := o.split()
	return moveObservation(share, st)
}

func moveObservation(share string, st *smb2.FileStat) (string, int64) {
	if st == nil || !st.Mode().IsRegular() ||
		st.FileId == 0 || st.CreationTime.Unix() <= 0 || st.ChangeTime.Unix() <= 0 {
		return "", 0
	}
	revision := st.ChangeTime.UnixNano()
	if revision <= 0 {
		return "", 0
	}
	return fmt.Sprintf("%s:%x:%d.%09d", strings.ToLower(share), st.FileId, st.CreationTime.Unix(), st.CreationTime.Nanosecond()), revision
}

// NewObservedObject returns the same stat fields as a directory listing, including
// the server's file reference number. SMB's ordinary path stat omits that number.
func (f *Fs) NewObservedObject(ctx context.Context, remote string) (_ fs.Object, err error) {
	share, name := f.split(remote)
	if share == "" || name == "" {
		return nil, fs.ErrorIsDir
	}
	cn, err := f.getConnection(ctx, share)
	if err != nil {
		return nil, err
	}
	defer func() { f.putConnection(&cn, err) }()
	handle, err := cn.smbShare.WithContext(ctx).Open(f.toSambaPath(name))
	if err != nil {
		return nil, translateError(err, false)
	}
	info, err := handle.Stat()
	closeErr := handle.Close()
	if err != nil {
		return nil, translateError(err, false)
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if info.IsDir() {
		return nil, fs.ErrorIsDir
	}
	return f.makeEntry(share, name, info), nil
}

// MoveIfObserved moves within an existing share without creating parent folders.
// SMB enforces destination exclusivity and keeps the checked handle open during
// the rename. Metadata-only updates accepted by the server stay with that file.
func (f *Fs) MoveIfObserved(ctx context.Context, source, destination, id string, revision int64) (err error) {
	srcShare, srcPath := f.split(source)
	dstShare, dstPath := f.split(destination)
	if id == "" || revision <= 0 || srcShare == "" || srcPath == "" || dstPath == "" || srcShare != dstShare {
		return fs.ErrorCantMove
	}
	cn, err := f.getConnection(ctx, srcShare)
	if err != nil {
		return err
	}
	defer func() { f.putConnection(&cn, err) }()
	err = cn.smbShare.WithContext(ctx).RenameNoReplaceIf(f.toSambaPath(srcPath), f.toSambaPath(dstPath), func(st *smb2.FileStat) error {
		got, version := moveObservation(srcShare, st)
		if got != id || version != revision {
			return ErrMoveSourceChanged
		}
		return ctx.Err()
	})
	if errors.Is(err, os.ErrExist) {
		return fs.ErrorDirExists
	}
	return err
}

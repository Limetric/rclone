package drive

import (
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"testing"

	rfs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/require"
	driveapi "google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

func TestCheckRestoreDestinationRejectsOccupiedName(t *testing.T) {
	ctx := t.Context()
	client := &http.Client{Transport: conditionalTestTransport(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "GET", req.Method)
		var body string
		switch req.URL.Path {
		case "/drive/v3/files/original":
			body = `{"id":"original","name":"report.txt","version":"7","trashed":true,"explicitlyTrashed":true,"parents":["parent"],"md5Checksum":"abc","mimeType":"text/plain"}`
		case "/drive/v3/files":
			require.Contains(t, req.URL.Query().Get("q"), "trashed=false")
			body = `{"files":[{"id":"competitor","name":"REPORT.TXT","parents":["parent"],"md5Checksum":"abc","mimeType":"text/plain"}]}`
		default:
			return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	svc, err := driveapi.NewService(ctx, option.WithHTTPClient(client))
	require.NoError(t, err)
	f := &Fs{dirResourceKeys: new(sync.Map), client: client, svc: svc, pacer: rfs.NewPacer(ctx, pacer.NewGoogleDrive()), rootFolderID: "parent"}
	f.dirCache = dircache.New("", "parent", f)
	revision, err := f.TrashedRevision(ctx, "report.txt", "original")
	require.NoError(t, err)
	require.EqualValues(t, 7, revision)
	_, err = f.TrashedRevision(ctx, "other.txt", "original")
	require.Error(t, err)
	_, err = f.CheckRestoreDestination(ctx, "report.txt", "original", 7)
	require.ErrorIs(t, err, fs.ErrExist)
}

func TestRestoreReconcilesConcurrentNameCollision(t *testing.T) {
	for _, scenario := range []string{"restored", "racing name", "racing edit"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			trashed, revision := true, 7
			var trashCalls int
			client := &http.Client{Transport: conditionalTestTransport(func(req *http.Request) (*http.Response, error) {
				code, body := 200, ""
				switch req.Method + " " + req.URL.Path {
				case "GET /drive/v3/files/original":
					body = `{"id":"original","name":"report","version":"7","trashed":true,"explicitlyTrashed":true,"parents":["parent"],"md5Checksum":"abc","mimeType":"text/plain"}`
				case "GET /drive/v3/files":
					switch {
					case trashed:
						body = `{"files":[]}`
					case scenario == "restored":
						body = `{"files":[{"id":"original","name":"report","version":"8","parents":["parent"],"md5Checksum":"abc","mimeType":"text/plain"}]}`
					default:
						body = `{"files":[{"id":"competitor","name":"Report","parents":["parent"],"md5Checksum":"abc","mimeType":"text/plain"}]}`
						if scenario == "racing edit" {
							revision = 9
						}
					}
				case "GET /drive/v2/files/original":
					body = fmt.Sprintf(`{"version":"%d","etag":"\"v%d\""}`, revision, revision)
				case "POST /drive/v2/files/original/untrash":
					require.Equal(t, `"v7"`, req.Header.Get("If-Match"))
					trashed, revision = false, 8
					body = `{"id":"original","version":"8","labels":{"trashed":false}}`
				case "POST /drive/v2/files/original/trash":
					require.Equal(t, `"v8"`, req.Header.Get("If-Match"))
					trashCalls++
					trashed = true
					body = `{"id":"original","version":"9","labels":{"trashed":true}}`
				default:
					return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			svc, err := driveapi.NewService(ctx, option.WithHTTPClient(client))
			require.NoError(t, err)
			f := &Fs{dirResourceKeys: new(sync.Map), client: client, svc: svc, pacer: rfs.NewPacer(ctx, pacer.NewGoogleDrive()), rootFolderID: "parent"}
			f.dirCache = dircache.New("", "parent", f)
			got, err := f.RestoreIfUnchanged(ctx, "report", "original", 7)
			require.EqualValues(t, 8, got)
			switch scenario {
			case "restored":
				require.NoError(t, err)
				require.False(t, trashed)
			case "racing name":
				require.ErrorIs(t, err, fs.ErrExist)
				var collision *RestoreCollision
				require.ErrorAs(t, err, &collision)
				require.EqualValues(t, 9, collision.TrashRevision)
				require.True(t, trashed)
				require.Equal(t, 1, trashCalls)
			case "racing edit":
				require.Error(t, err)
				require.ErrorIs(t, err, fs.ErrExist)
				var collision *RestoreCollision
				require.ErrorAs(t, err, &collision)
				require.Zero(t, collision.TrashRevision)
				require.False(t, trashed)
				require.Zero(t, trashCalls)
			}
		})
	}
}

func TestDeleteTrashedFileRequiresObservedRevisionAtCommit(t *testing.T) {
	for _, raced := range []bool{false, true} {
		ctx := t.Context()
		var requests int
		client := &http.Client{Transport: conditionalTestTransport(func(req *http.Request) (*http.Response, error) {
			code, body := 200, ""
			switch req.Method + " " + req.URL.Path {
			case "GET /drive/v3/files/original":
				body = `{"id":"original","name":"report","version":"7","trashed":true,"explicitlyTrashed":true,"parents":["parent"],"md5Checksum":"abc","mimeType":"text/plain"}`
			case "GET /drive/v2/files/original":
				body = `{"version":"7","etag":"\"observed\""}`
			case "DELETE /drive/v2/files/original":
				require.Equal(t, `"observed"`, req.Header.Get("If-Match"))
				requests++
				code = http.StatusNoContent
				if raced {
					code = http.StatusPreconditionFailed
					body = `{"error":{"code":412,"message":"changed"}}`
				}
			default:
				return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}
		svc, err := driveapi.NewService(ctx, option.WithHTTPClient(client))
		require.NoError(t, err)
		f := &Fs{dirResourceKeys: new(sync.Map), client: client, svc: svc, pacer: rfs.NewPacer(ctx, pacer.NewGoogleDrive()), rootFolderID: "parent"}
		f.dirCache = dircache.New("", "parent", f)
		deleted, err := f.DeleteTrashedIfUnchanged(ctx, "report", "original", 6)
		require.NoError(t, err)
		require.False(t, deleted)
		require.Zero(t, requests)
		deleted, err = f.DeleteTrashedIfUnchanged(ctx, "report", "original", 7)
		require.NoError(t, err)
		require.Equal(t, !raced, deleted)
		require.Equal(t, 1, requests)
	}
}

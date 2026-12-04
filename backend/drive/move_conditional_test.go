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

func TestMoveIfUnchanged(t *testing.T) {
	for _, scenario := range []string{"success", "root destination", "case-only rename", "source changed", "name occupied", "racing name", "changed parent"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			patches := 0
			client := &http.Client{Transport: conditionalTestTransport(func(req *http.Request) (*http.Response, error) {
				var body string
				switch req.Method + " " + req.URL.Path {
				case "GET /drive/v3/files":
					switch {
					case scenario == "name occupied" || scenario == "racing name" && patches > 0:
						body = `{"files":[{"id":"other","name":"NEW","mimeType":"text/plain","md5Checksum":"abc"}]}`
					case scenario == "case-only rename" && patches == 0:
						body = `{"files":[{"id":"id","name":"NEW","version":"7","mimeType":"text/plain","md5Checksum":"abc"}]}`
					case patches > 0:
						body = `{"files":[{"id":"id","name":"new","version":"8","mimeType":"text/plain","md5Checksum":"abc"}]}`
					default:
						body = `{"files":[]}`
					}
				case "GET /drive/v2/files/id":
					v := 7
					if scenario == "source changed" {
						v++
					}
					body = fmt.Sprintf(`{"version":"%d","etag":"\"tag\""}`, v)
				case "PATCH /drive/v2/files/id":
					patches++
					require.Equal(t, `"tag"`, req.Header.Get("If-Match"))
					if scenario == "case-only rename" {
						require.False(t, req.URL.Query().Has("addParents"))
						require.False(t, req.URL.Query().Has("removeParents"))
					} else {
						require.Equal(t, "from", req.URL.Query().Get("removeParents"))
						require.Equal(t, "to", req.URL.Query().Get("addParents"))
					}
					payload, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.JSONEq(t, `{"title":"new"}`, string(payload))
					body = `{"id":"id","title":"new","version":"8","parents":[{"id":"to"}]}`
				default:
					return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			svc, err := driveapi.NewService(ctx, option.WithHTTPClient(client))
			require.NoError(t, err)
			f := &Fs{dirResourceKeys: new(sync.Map), client: client, svc: svc, pacer: rfs.NewPacer(ctx, pacer.NewGoogleDrive()), rootFolderID: "root"}
			f.dirCache = dircache.New("", "to", f)
			require.NoError(t, f.dirCache.FindRoot(ctx, false))
			f.dirCache.Put("dest", "to")
			o := &Object{baseObject: baseObject{fs: f, remote: "source/old", id: "id", parents: []string{"from"}}, version: 7, md5sum: "abc"}
			if scenario == "case-only rename" {
				o.remote = "dest/NEW"
				o.parents = []string{"to"}
			}
			parent := "to"
			if scenario == "changed parent" {
				parent = "other"
			}
			target := "dest/new"
			if scenario == "root destination" {
				target, parent = "new", ""
			}
			got, err := o.MoveIfUnchanged(ctx, target, parent, 7)
			switch scenario {
			case "success", "root destination", "case-only rename":
				require.NoError(t, err)
			case "racing name", "name occupied":
				require.ErrorIs(t, err, fs.ErrExist)
			default:
				require.Error(t, err)
			}
			if scenario == "success" || scenario == "root destination" || scenario == "case-only rename" || scenario == "racing name" {
				require.Equal(t, 1, patches)
				require.EqualValues(t, 8, got)
			} else {
				require.Zero(t, patches)
				require.Zero(t, got)
			}
		})
	}
}

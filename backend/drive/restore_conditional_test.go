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
	_, err = f.CheckRestoreDestination(ctx, "report.txt", "original", 7)
	require.ErrorIs(t, err, fs.ErrExist)
}

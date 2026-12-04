package drive

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type conditionalTestTransport func(*http.Request) (*http.Response, error)

func (f conditionalTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpdateIfUnchanged(t *testing.T) {
	for _, outcome := range []string{"success", "old snapshot", "weak validator", "stale upload", "lost reply", "redirect", "unsafe header"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			gets, uploads := 0, 0
			f := &Fs{pacer: fs.NewPacer(ctx, pacer.NewGoogleDrive()), conditionalHeaderOverride: outcome == "unsafe header"}
			f.client = &http.Client{Transport: conditionalTestTransport(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, "file/key", req.Header.Get("X-Goog-Drive-Resource-Keys"))
				response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: req}
				var body string
				switch req.Method {
				case "GET":
					gets++
					assert.Equal(t, "/drive/v2/files/file", req.URL.Path)
					version, tag := 7, `"old"`
					if outcome == "old snapshot" {
						version++
					}
					if outcome == "weak validator" {
						tag = `W/"old"`
					}
					body = fmt.Sprintf(`{"version":"%d","etag":%q}`, version, tag)
				case "PUT":
					uploads++
					assert.Equal(t, "/upload/drive/v2/files/file", req.URL.Path)
					assert.Equal(t, "multipart", req.URL.Query().Get("uploadType"))
					assert.Equal(t, `"old"`, req.Header.Get("If-Match"))
					defer req.Body.Close()
					sent, err := io.ReadAll(req.Body)
					assert.NoError(t, err)
					assert.Contains(t, string(sent), "new bytes")
					switch outcome {
					case "stale upload":
						response.StatusCode = http.StatusPreconditionFailed
					case "lost reply":
						return nil, io.ErrUnexpectedEOF
					case "redirect":
						response.StatusCode = http.StatusTemporaryRedirect
						response.Header.Set("Location", "https://other.invalid/file")
					default:
						body = `{"id":"file","version":"8","md5Checksum":"abc","fileSize":"9","modifiedDate":"2024-01-02T03:04:05Z"}`
					}
				default:
					t.Fatalf("unexpected method %s", req.Method)
				}
				response.Body = io.NopCloser(strings.NewReader(body))
				return response, nil
			})}
			key := "key"
			o := &Object{baseObject: baseObject{id: "file", remote: "notes", fs: f, resourceKey: &key}, version: 7, md5sum: "old"}
			src := object.NewStaticObjectInfo("notes", time.Now(), 9, true, nil, f)
			swapped, err := o.UpdateIfUnchanged(ctx, strings.NewReader("new bytes"), src)
			if outcome == "lost reply" || outcome == "redirect" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, outcome == "success", swapped)
			if swapped {
				assert.EqualValues(t, 8, o.version)
				assert.EqualValues(t, 9, o.Size())
				assert.Equal(t, "abc", o.md5sum)
			} else {
				assert.EqualValues(t, 7, o.version)
				assert.Equal(t, "old", o.md5sum)
			}
			switch outcome {
			case "unsafe header":
				assert.Zero(t, gets)
				assert.Zero(t, uploads)
			case "old snapshot", "weak validator":
				assert.Equal(t, 1, gets)
				assert.Zero(t, uploads)
			default:
				assert.Equal(t, 1, gets)
				assert.Equal(t, 1, uploads)
			}
		})
	}
}

func TestTrashIfUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		parents              []string
		status               int
		reply                string
		wantTrash, wantError bool
	}{
		{name: "accepted", status: 200, reply: `{"id":"file","version":"10","labels":{"trashed":true}}`, wantTrash: true},
		{name: "concurrent change", status: 412},
		{name: "unchanged revision", status: 200, reply: `{"id":"file","version":"7","labels":{"trashed":true}}`, wantError: true},
		{name: "wrong id", status: 200, reply: `{"id":"new","labels":{"trashed":true}}`, wantError: true},
		{name: "unconfirmed", status: 200, reply: `{"id":"file"}`, wantError: true},
		{name: "multiple parents", parents: []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := &Fs{pacer: fs.NewPacer(ctx, pacer.NewGoogleDrive())}
			var calls []string
			f.client = &http.Client{Transport: conditionalTestTransport(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.Method+" "+req.URL.Path)
				code, body := 200, `{"version":"7","etag":"\"snapshot\""}`
				assert.Equal(t, "file/key", req.Header.Get("X-Goog-Drive-Resource-Keys"))
				if req.Method == "POST" {
					assert.Equal(t, `"snapshot"`, req.Header.Get("If-Match"))
					code, body = tc.status, tc.reply
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			key := "key"
			o := &Object{baseObject: baseObject{fs: f, id: "file", resourceKey: &key, parents: tc.parents}, md5sum: "old", version: 7}
			trashed, err := o.TrashIfUnchanged(ctx, o.Revision()-1)
			require.NoError(t, err)
			require.False(t, trashed)
			require.Empty(t, calls)
			trashed, err = o.TrashIfUnchanged(ctx, o.Revision())
			assert.Equal(t, tc.wantTrash, trashed)
			if trashed {
				require.EqualValues(t, 10, o.Revision())
			} else {
				require.EqualValues(t, 7, o.Revision())
			}
			assert.Equal(t, tc.wantError, err != nil)
			if tc.parents == nil {
				assert.Equal(t, []string{"GET /drive/v2/files/file", "POST /drive/v2/files/file/trash"}, calls)
			} else {
				assert.Empty(t, calls)
			}
		})
	}
}

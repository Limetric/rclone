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

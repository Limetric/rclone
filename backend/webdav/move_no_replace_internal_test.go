package webdav

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/webdav"
)

func TestMoveNoReplace(t *testing.T) {
	for _, outcome := range []string{"created", "raced", "redirected", "lost reply", "multistatus", "reserved header"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, ci := fs.AddConfig(t.Context())
			root := t.TempDir()
			dest := filepath.Join(root, "report #1")
			require.NoError(t, os.WriteFile(filepath.Join(root, "stage"), []byte("ours"), 0600))
			var moves, redirects atomic.Int32
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirects.Add(1)
				w.WriteHeader(http.StatusBadRequest)
			}))
			t.Cleanup(second.Close)
			dav := webdav.Handler{FileSystem: webdav.Dir(root), LockSystem: webdav.NewMemLS()}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer fixture-token", r.Header.Get("Authorization"))
				if r.Method == "MOVE" {
					moves.Add(1)
					assert.Equal(t, "F", r.Header.Get("Overwrite"))
					switch outcome {
					case "raced":
						// Another client creates the file immediately before the MOVE.
						if err := os.WriteFile(dest, []byte("theirs"), 0600); err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
					case "multistatus":
						w.WriteHeader(http.StatusMultiStatus)
						return
					case "redirected":
						http.Redirect(w, r, second.URL, http.StatusTemporaryRedirect)
						return
					case "lost reply":
						if err := os.Rename(filepath.Join(root, "stage"), dest); err != nil {
							t.Error(err)
						}
						// The mutation committed, but the client only receives EOF.
						panic(http.ErrAbortHandler)
					}
				}
				dav.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			if outcome == "reserved header" {
				ci.Headers = append(ci.Headers, &fs.HTTPOption{Key: "Overwrite", Value: "T"})
			}
			remote, err := NewFs(ctx, "test", "", configmap.Simple{"url": server.URL, "vendor": "other", "bearer_token": "fixture-token"})
			require.NoError(t, err)
			f := remote.(*Fs)
			staged, err := f.NewObject(ctx, "stage")
			require.NoError(t, err)
			got, err := f.MoveNoReplace(ctx, staged, "report #1")
			if outcome == "reserved header" {
				require.ErrorIs(t, err, fs.ErrorCantMove)
				assert.Zero(t, moves.Load())
				return
			}
			assert.EqualValues(t, 1, moves.Load())
			assert.Zero(t, redirects.Load())
			switch outcome {
			case "created", "lost reply":
				if outcome == "created" {
					require.NoError(t, err)
					assert.Equal(t, "report #1", got.Remote())
				} else {
					require.Error(t, err)
				}
				data, err := os.ReadFile(dest)
				require.NoError(t, err)
				assert.Equal(t, "ours", string(data))
			case "raced":
				require.ErrorIs(t, err, fs.ErrorDirExists)
				data, err := os.ReadFile(dest)
				require.NoError(t, err)
				assert.Equal(t, "theirs", string(data))
			case "redirected", "multistatus":
				require.Error(t, err)
				assert.FileExists(t, filepath.Join(root, "stage"))
				assert.NoFileExists(t, dest)
			}
		})
	}
}

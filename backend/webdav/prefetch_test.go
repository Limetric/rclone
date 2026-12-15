package webdav

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/require"
)

func TestBoundedDirectory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<multistatus xmlns="DAV:">`+strings.Repeat(" ", 32768)+`</multistatus>`)
	}))
	defer server.Close()
	f, err := NewFs(t.Context(), "test", "", configmap.Simple{"url": server.URL, "vendor": "other"})
	require.NoError(t, err)
	_, err = f.(*Fs).ListBounded(t.Context(), "folder", 1)
	require.ErrorIs(t, err, fs.ErrorListLimit)
	_, err = f.List(t.Context(), "folder")
	require.NoError(t, err)
}

//go:build !plan9 && !solaris

package iclouddrive

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/rclone/rclone/backend/iclouddrive/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/dircache"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testListingFs(t *testing.T, handler http.HandlerFunc) *Fs {
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := api.New("", "", "", "", nil, nil, "test", "")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"webservices":{"drivews":{"url":%q},"docws":{"url":%q}}}`, server.URL, server.URL)), &client.Session.AccountInfo))
	service, err := client.DriveService()
	require.NoError(t, err)
	f := &Fs{name: "test-list", service: service, pacer: fs.NewPacer(t.Context(), pacer.NewDefault()), lists: &listingQueue{}}
	f.features = (&fs.Features{}).Fill(t.Context(), f)
	f.dirCache = dircache.New("", "root", f)
	return f
}

func TestBatchVFSListings(t *testing.T) {
	children := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	var mu sync.Mutex
	var requests [][]string
	f := testListingFs(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/retrieveItemDetailsInFolders", r.URL.Path)
		var query []api.DriveItem
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&query)) {
			w.WriteHeader(400)
			return
		}
		var ids []string
		var response []api.DriveItem
		for _, q := range query {
			id := q.Drivewsid
			ids = append(ids, id)
			folder := api.DriveItem{Drivewsid: id, Type: "FOLDER", Status: "OK"}
			if id == "root" {
				for _, name := range children {
					folder.Items = append(folder.Items, &api.DriveItem{Drivewsid: name, Name: name, Type: "FOLDER", Etag: "tag", NumberOfItems: new(int64(1))})
				}
			} else {
				folder.Items = []*api.DriveItem{{Name: id, Extension: "txt", Type: "FILE"}}
			}
			response = append([]api.DriveItem{folder}, response...)
		}
		mu.Lock()
		requests = append(requests, ids)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(response))
	})
	opt := vfscommon.Opt
	opt.CacheMode = vfscommon.CacheModeOff
	v := vfs.New(context.Background(), f, &opt)
	defer v.Shutdown()
	_, err := v.ReadDir("")
	require.NoError(t, err)
	require.NoError(t, v.Prefetch(t.Context(), children, 256))
	mu.Lock()
	assert.Len(t, requests, 2)
	mu.Unlock()
	var wg sync.WaitGroup
	for _, dir := range children {
		wg.Go(func() {
			rows, err := v.ReadDir(dir)
			if assert.NoError(t, err) && assert.Len(t, rows, 1) {
				assert.Equal(t, dir+".txt", rows[0].Name())
			}
		})
	}
	wg.Wait()
	_, err = v.ReadDir("a")
	require.NoError(t, err)
	root, err := v.Root()
	require.NoError(t, err)
	root.ForgetPath("b/.cloudmount-refresh", fs.EntryObject)
	_, err = v.ReadDir("b")
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 3)
	assert.Equal(t, []string{"root"}, requests[0])
	assert.ElementsMatch(t, children, requests[1])
	assert.Equal(t, []string{"b"}, requests[2])
}

func TestBatchPartialResponse(t *testing.T) {
	f := testListingFs(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"drivewsid":"failed","status":"NOT_FOUND"},{"drivewsid":"ok","status":"OK","items":[]},{"drivewsid":"dup"},{"drivewsid":"dup"},null]`))
	})
	ctx := t.Context()
	var wg sync.WaitGroup
	for _, id := range []string{"ok", "failed", "missing", "dup"} {
		wg.Go(func() {
			items, err := f.listAll(ctx, id)
			if id == "ok" {
				assert.NoError(t, err)
				assert.Empty(t, items)
			} else {
				assert.Error(t, err)
			}
		})
	}
	wg.Wait()
}

func TestBatchCanceledListing(t *testing.T) {
	f := testListingFs(t, func(w http.ResponseWriter, r *http.Request) { t.Error("canceled listing reached server") })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.listAll(ctx, "a")
	require.ErrorIs(t, err, context.Canceled)
}

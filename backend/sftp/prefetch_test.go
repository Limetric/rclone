//go:build !plan9

package sftp

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"
	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/require"
)

type testChannel struct {
	sshSession
	net.Conn
}

func (s testChannel) StdinPipe() (io.WriteCloser, error) { return s.Conn, nil }
func (s testChannel) StdoutPipe() (io.Reader, error)     { return s.Conn, nil }
func (s testChannel) RequestSubsystem(string) error      { return nil }
func (s testChannel) Close() error                       { return s.Conn.Close() }

type testSessionClient struct {
	reusableTestSSHClient
	channel testChannel
}

func (c testSessionClient) NewSession() (sshSession, error) { return c.channel, nil }

func TestBoundedDirectory(t *testing.T) {
	for _, n := range []int{1, 3, 200} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			root := t.TempDir()
			for i := range n {
				require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprint(i)), nil, 0600))
			}
			client, server := net.Pipe()
			srv, err := sftp.NewServer(server, sftp.WithServerWorkingDirectory(root))
			require.NoError(t, err)
			done := make(chan struct{})
			go func() { defer close(done); _ = srv.Serve() }()
			defer func() { _ = srv.Close(); <-done }()
			f := &Fs{pool: []*conn{{sshClient: testSessionClient{channel: testChannel{Conn: client}}}}}
			f.opt.ChunkSize = 32768
			f.opt.Concurrency = 4
			entries, err := f.ListBounded(t.Context(), "", 2)
			if n > 2 {
				require.ErrorIs(t, err, fs.ErrorListLimit)
				require.Empty(t, entries)
			} else {
				require.NoError(t, err)
				require.Len(t, entries, 1)
				require.Equal(t, "0", entries[0].Remote())
			}
		})
	}
}

func TestCancelBoundedDirectory(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	f := &Fs{pool: []*conn{{sshClient: testSessionClient{channel: testChannel{Conn: client}}}}}
	f.opt.ChunkSize = 32768
	f.opt.Concurrency = 4
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _, _ = server.Read(make([]byte, 128)); cancel() }()
	_, err := f.ListBounded(ctx, "", 2)
	require.ErrorIs(t, err, context.Canceled)
}

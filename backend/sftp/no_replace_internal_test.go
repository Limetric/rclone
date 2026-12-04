//go:build !plan9

package sftp

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"
	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/require"
)

type reusableTestSSHClient struct{ sshClient }

func (reusableTestSSHClient) CanReuse() bool { return true }

func TestMoveNoReplace(t *testing.T) {
	for _, name := range []string{"free name", "racing writer", "racing directory", "no hardlink extension"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			if name == "no hardlink extension" {
				require.NoError(t, sftp.SetSFTPExtensions())
				t.Cleanup(func() {
					require.NoError(t, sftp.SetSFTPExtensions("hardlink@openssh.com", "posix-rename@openssh.com", "statvfs@openssh.com"))
				})
			}
			clientConn, serverConn := net.Pipe()
			server, err := sftp.NewServer(serverConn, sftp.WithServerWorkingDirectory(root))
			require.NoError(t, err)
			done := make(chan struct{})
			go func() { defer close(done); _ = server.Serve() }()
			client, err := sftp.NewClientPipe(clientConn, clientConn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close(); _ = server.Close(); <-done })
			f := &Fs{pool: []*conn{{sftpClient: client, sshClient: reusableTestSSHClient{}}}}
			require.NoError(t, os.WriteFile(filepath.Join(root, "staged"), []byte("finished upload"), 0600))
			src, err := f.NewObject(ctx, "staged")
			require.NoError(t, err)
			_, err = f.NewObject(ctx, "target")
			require.ErrorIs(t, err, fs.ErrorObjectNotFound)
			dstPath := filepath.Join(root, "target")
			switch name {
			case "racing writer":
				require.NoError(t, os.WriteFile(dstPath, []byte("other bytes"), 0600))
			case "racing directory":
				require.NoError(t, os.Mkdir(dstPath, 0700))
			}
			dst, err := f.MoveNoReplace(ctx, src, "target")
			if name == "free name" {
				require.NoError(t, err)
				require.Equal(t, "target", dst.Remote())
				require.Equal(t, src.Size(), dst.Size())
				body, err := os.ReadFile(dstPath)
				require.NoError(t, err)
				require.Equal(t, "finished upload", string(body))
				_, err = os.Stat(filepath.Join(root, "staged"))
				require.True(t, errors.Is(err, os.ErrNotExist))
				return
			}
			require.Nil(t, dst)
			if name == "no hardlink extension" {
				require.ErrorIs(t, err, fs.ErrorNotImplemented)
				_, statErr := os.Stat(dstPath)
				require.ErrorIs(t, statErr, os.ErrNotExist)
			} else {
				require.ErrorIs(t, err, fs.ErrorDirExists)
				if name == "racing writer" {
					body, err := os.ReadFile(dstPath)
					require.NoError(t, err)
					require.Equal(t, "other bytes", string(body))
				}
				if name == "racing directory" {
					st, err := os.Stat(dstPath)
					require.NoError(t, err)
					require.True(t, st.IsDir())
				}
			}
			body, err := os.ReadFile(filepath.Join(root, "staged"))
			require.NoError(t, err)
			require.Equal(t, "finished upload", string(body))
		})
	}
}

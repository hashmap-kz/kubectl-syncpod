package pipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/stretchr/testify/require"
)

type fakeEntry struct {
	mode    fs.FileMode
	content []byte
	target  string
}

type fakeFileInfo struct {
	name string
	mode fs.FileMode
	size int64
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

type sliceLister []fs.FileInfo

func (l sliceLister) ListAt(ls []fs.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(ls, l[offset:])
	if n < len(ls) {
		return n, io.EOF
	}
	return n, nil
}

type fakeSFTPFS struct {
	entries         map[string]fakeEntry
	openedDirOrLink atomic.Bool
}

func newFakeSFTPFS(entries map[string]fakeEntry) *fakeSFTPFS {
	cleaned := make(map[string]fakeEntry, len(entries))
	for k, v := range entries {
		cleaned[path.Clean(k)] = v
	}
	return &fakeSFTPFS{entries: cleaned}
}

func (f *fakeSFTPFS) resolve(p string) (fakeEntry, error) {
	cur := path.Clean(p)
	for i := 0; i < 16; i++ {
		e, ok := f.entries[cur]
		if !ok {
			return fakeEntry{}, os.ErrNotExist
		}
		if e.mode&os.ModeSymlink == 0 {
			return e, nil
		}
		if path.IsAbs(e.target) {
			cur = path.Clean(e.target)
		} else {
			cur = path.Clean(path.Join(path.Dir(cur), e.target))
		}
	}
	return fakeEntry{}, os.ErrInvalid
}

func (f *fakeSFTPFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	p := path.Clean(r.Filepath)
	e, ok := f.entries[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	if e.mode.IsDir() {
		f.openedDirOrLink.Store(true)
		return nil, sftp.ErrSSHFxFailure
	}
	if e.mode&os.ModeSymlink != 0 {
		target, err := f.resolve(p)
		if err != nil || target.mode.IsDir() || !target.mode.IsRegular() {
			f.openedDirOrLink.Store(true)
			return nil, sftp.ErrSSHFxFailure
		}
		return bytes.NewReader(target.content), nil
	}
	if !e.mode.IsRegular() {
		f.openedDirOrLink.Store(true)
		return nil, sftp.ErrSSHFxFailure
	}
	return bytes.NewReader(e.content), nil
}

func (f *fakeSFTPFS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	p := path.Clean(r.Filepath)
	e, ok := f.entries[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return sliceLister{fakeFileInfo{
		name: path.Base(p),
		mode: e.mode,
		size: int64(len(e.content)),
	}}, nil
}

func (f *fakeSFTPFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	p := path.Clean(r.Filepath)
	switch r.Method {
	case "List":
		e, ok := f.entries[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		if !e.mode.IsDir() {
			return nil, os.ErrInvalid
		}
		prefix := p
		if prefix != "/" {
			prefix += "/"
		}
		keys := make([]string, 0, len(f.entries))
		for k := range f.entries {
			if k == p || !strings.HasPrefix(k, prefix) {
				continue
			}
			rest := strings.TrimPrefix(k, prefix)
			if !strings.Contains(rest, "/") {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		infos := make([]fs.FileInfo, 0, len(keys))
		for _, k := range keys {
			entry := f.entries[k]
			infos = append(infos, fakeFileInfo{
				name: path.Base(k),
				mode: entry.mode,
				size: int64(len(entry.content)),
			})
		}
		return sliceLister(infos), nil
	case "Stat":
		e, err := f.resolve(p)
		if err != nil {
			return nil, err
		}
		return sliceLister{fakeFileInfo{
			name: path.Base(p),
			mode: e.mode,
			size: int64(len(e.content)),
		}}, nil
	case "Readlink":
		e, ok := f.entries[p]
		if !ok || e.mode&os.ModeSymlink == 0 {
			return nil, os.ErrNotExist
		}
		return sliceLister{fakeFileInfo{name: e.target, mode: e.mode}}, nil
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

func closeQuietly(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
		t.Logf("close error: %v", err)
	}
}

func newTestSFTPClient(t *testing.T, vfs *fakeSFTPFS) *sftp.Client {
	t.Helper()
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	srv := sftp.NewRequestServer(
		struct {
			io.Reader
			io.WriteCloser
		}{Reader: serverR, WriteCloser: serverW},
		sftp.Handlers{
			FileGet:  vfs,
			FileList: vfs,
		},
	)

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- srv.Serve()
	}()

	client, err := sftp.NewClientPipe(clientR, clientW)
	require.NoError(t, err)

	t.Cleanup(func() {
		closeQuietly(t, clientW)
		closeQuietly(t, serverW)
		closeQuietly(t, srv)
		closeQuietly(t, client)
		closeQuietly(t, clientR)
		closeQuietly(t, serverR)
		if serveErr := <-serveErrCh; serveErr != nil && !errors.Is(serveErr, io.EOF) {
			t.Logf("sftp test server exited: %v", serveErr)
		}
	})

	return client
}

func TestDownloadFiles_HandlesSymlinksAndSpecialFiles(t *testing.T) {
	vfs := newFakeSFTPFS(map[string]fakeEntry{
		"/pgdata":                     {mode: fs.ModeDir | 0o755},
		"/pgdata/pg14":                {mode: fs.ModeDir | 0o755},
		"/pgdata/pg14/PG_VERSION":     {mode: 0o644, content: []byte("14\n")},
		"/pgdata/pg14/global":         {mode: fs.ModeDir | 0o755},
		"/pgdata/pg14/global/pg_ctrl": {mode: 0o644, content: []byte("ctrl-bytes")},
		"/pgdata/pg14/pg_wal":         {mode: os.ModeSymlink | 0o777, target: "../pg14_wal"},
		"/pgdata/pg14/current_file":   {mode: os.ModeSymlink | 0o777, target: "PG_VERSION"},
		"/pgdata/pg14/broken_link":    {mode: os.ModeSymlink | 0o777, target: "does_not_exist"},
		"/pgdata/pg14/.s.PGSQL.5432":  {mode: os.ModeSocket | 0o777},
		"/pgdata/pg14_wal":            {mode: fs.ModeDir | 0o755},
		"/pgdata/pg14_wal/00000001":   {mode: 0o644, content: []byte("wal-segment")},
	})

	client := newTestSFTPClient(t, vfs)
	dst := t.TempDir()

	err := downloadFiles(context.Background(), client, "/pgdata", dst, 2)
	require.NoError(t, err)
	require.False(t, vfs.openedDirOrLink.Load(), "must not attempt to open directory symlink or special file")

	dstFS := os.DirFS(dst)
	expected := map[string]string{
		"pg14/PG_VERSION":     "14\n",
		"pg14/global/pg_ctrl": "ctrl-bytes",
		"pg14/current_file":   "14\n",
		"pg14_wal/00000001":   "wal-segment",
	}
	for rel, want := range expected {
		got, readErr := fs.ReadFile(dstFS, rel)
		require.NoError(t, readErr, "expected %s to be downloaded", rel)
		require.Equal(t, want, string(got), "content mismatch for %s", rel)
	}

	for _, skipped := range []string{"pg14/pg_wal", "pg14/broken_link", "pg14/.s.PGSQL.5432"} {
		_, statErr := fs.Stat(dstFS, skipped)
		require.ErrorIs(t, statErr, os.ErrNotExist, "expected %s to be skipped", skipped)
	}
}

func TestGetFilesToDownload_RegularTree(t *testing.T) {
	vfs := newFakeSFTPFS(map[string]fakeEntry{
		"/data":           {mode: fs.ModeDir | 0o755},
		"/data/a.txt":     {mode: 0o644, content: []byte("hello")},
		"/data/sub":       {mode: fs.ModeDir | 0o755},
		"/data/sub/b.txt": {mode: 0o644, content: []byte("world")},
	})

	client := newTestSFTPClient(t, vfs)
	dst := t.TempDir()

	jobs, err := getFilesToDownload(client, "/data", dst)
	require.NoError(t, err)
	require.Len(t, jobs, 4)

	err = downloadFiles(context.Background(), client, "/data", dst, 2)
	require.NoError(t, err)

	dstFS := os.DirFS(dst)
	gotA, err := fs.ReadFile(dstFS, "a.txt")
	require.NoError(t, err)
	require.Equal(t, "hello", string(gotA))

	gotB, err := fs.ReadFile(dstFS, "sub/b.txt")
	require.NoError(t, err)
	require.Equal(t, "world", string(gotB))
}

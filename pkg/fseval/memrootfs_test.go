// SPDX-License-Identifier: Apache-2.0

package fseval

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type payloadStore struct {
	path   string
	size   int64
	closed bool
}

func (s *payloadStore) OpenPayload(path string) (io.WriteCloser, error) {
	s.path = path
	return s, nil
}

func (s *payloadStore) Write(p []byte) (int, error) { return len(p), nil }
func (s *payloadStore) Close() error {
	s.closed = true
	return nil
}
func (s *payloadStore) PayloadSize() int64 { return s.size }
func (s *payloadStore) PayloadMeta() any   { return s.closed }

func TestMemRootfsPayloadMeta(t *testing.T) {
	for _, size := range []int64{4, 5, 6} {
		store := &payloadStore{size: size}
		m := NewMemRootfs("/root", store)
		w, err := m.CreateWriter("/root/file")
		require.NoError(t, err)
		assert.Equal(t, "/root/file", store.path)
		for _, part := range []string{"he", "llo"} {
			n, err := io.WriteString(w, part)
			require.NoError(t, err)
			assert.Equal(t, len(part), n)
		}
		err = w.Close()
		node := m.Root().Children["file"]
		assert.EqualValues(t, 5, node.Size)
		assert.True(t, store.closed)
		if size == 5 {
			require.NoError(t, err)
			assert.Equal(t, true, node.PayloadMeta)
		} else {
			require.ErrorContains(t, err, "payload size")
			assert.Nil(t, node.PayloadMeta)
		}
	}
}

func TestMemRootfsStat(t *testing.T) {
	m := NewMemRootfs("/", nil)
	require.NoError(t, m.MkdirAll("/dev", 0o755))
	dev := unix.Mkdev(1, 3)
	require.NoError(t, m.Mknod("/dev/null", unix.S_IFCHR|0o660, dev))
	require.NoError(t, m.Lchown("/dev/null", 123, 456))
	atime, mtime := time.Unix(7, 8), time.Unix(9, 10)
	require.NoError(t, m.Lutimes("/dev/null", atime, mtime))
	require.NoError(t, m.Link("/dev/null", "/other"))
	st, err := m.Lstatx("/other")
	require.NoError(t, err)
	assert.EqualValues(t, unix.S_IFCHR|0o660, st.Mode)
	assert.Equal(t, dev, uint64(st.Rdev)) //nolint:unconvert // Rdev is int32 on Darwin.
	assert.EqualValues(t, 2, st.Nlink)
	assert.EqualValues(t, 123, st.Uid)
	assert.EqualValues(t, 456, st.Gid)
	assert.Equal(t, atime, time.Unix(st.Atim.Unix()))
	assert.Equal(t, mtime, time.Unix(st.Mtim.Unix()))
	require.NoError(t, m.RemoveAll("/dev"))
	other, err := m.Lstatx("/other")
	require.NoError(t, err)
	assert.Equal(t, st.Ino, other.Ino)
	assert.EqualValues(t, 1, other.Nlink)
	assert.EqualValues(t, 2, m.Root().Nlink)
}

func TestMemRootfsWalk(t *testing.T) {
	m := NewMemRootfs(".", nil)
	require.NoError(t, m.MkdirAll("a/sub", 0o755))
	require.NoError(t, m.Symlink("a", "b"))
	require.NoError(t, m.MkdirAll("c", 0o755))
	var paths []string
	require.NoError(t, m.Walk(".", func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, p)
		switch p {
		case "a":
			return filepath.SkipDir
		case "b":
			return filepath.SkipAll
		default:
			return nil
		}
	}))
	assert.Equal(t, []string{".", "a", "b"}, paths)
	entries, err := m.Readdir(".")
	require.NoError(t, err)
	require.Len(t, entries, 3)
	assert.Equal(t, "a", entries[0].Name())
	assert.Equal(t, os.ModeSymlink, entries[1].Mode().Type())
	assert.Equal(t, "c", entries[2].Name())
	_, err = m.CreateWriter("missing/file")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, m.RemoveAll("."))
	assert.Empty(t, m.Root().Children)
	assert.EqualValues(t, 2, m.Root().Nlink)
}

func TestMemRootfsDirectoryMask(t *testing.T) {
	for _, mask := range []os.FileMode{0, 0o002, 0o022, 0o027, 0o077} {
		m := NewMemRootfs("/", nil)
		m.Umask = mask
		require.NoError(t, m.MkdirAll("/a/b", 0o777))
		dir := m.Root().Children["a"]
		assert.Equal(t, 0o777&^mask, dir.Mode.Perm())
		assert.Equal(t, 0o777&^mask, dir.Children["b"].Mode.Perm())
		require.NoError(t, m.Chmod("/a", 0o777))
		m.Umask = 0o077
		require.NoError(t, m.MkdirAll("/a/c", 0o755))
		assert.Equal(t, os.FileMode(0o777), dir.Mode.Perm())
		assert.Equal(t, os.FileMode(0o700), dir.Children["c"].Mode.Perm())
	}
}

// SPDX-License-Identifier: Apache-2.0

package layer

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opencontainers/umoci/internal"
	"github.com/opencontainers/umoci/pkg/fseval"
)

const memRoot = "/memroot"

func memLayer(t testing.TB, entries ...tarDentry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range entries {
		hdr, data := tarFromDentry(entry)
		hdr.Mode = 0o644
		switch hdr.Typeflag {
		case tar.TypeDir:
			hdr.Mode = 0o755
		case tar.TypeSymlink:
			hdr.Mode = 0o777
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if data != nil {
			_, err := io.Copy(tw, data)
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

func TestMemRootfsMetadata(t *testing.T) {
	m := fseval.NewMemRootfs(memRoot, nil)
	opt := &UnpackOptions{FsEval: m}
	hdr, _ := tarFromDentry(tarDentry{path: "app", ftype: tar.TypeDir, xattrs: map[string]string{"user.keep": "one", "user.old": "old"}})
	hdr.Mode, hdr.Uid, hdr.Gid = 0o2750, 1234, 2345
	require.NoError(t, NewTarExtractor(opt).UnpackEntry(memRoot, hdr, nil))
	raw := memLayer(t, tarDentry{path: "app/file", contents: "data"})
	require.NoError(t, UnpackLayer(memRoot, bytes.NewReader(raw), opt))
	dir := m.Root().Children["app"]
	require.NotNil(t, dir)
	assert.Equal(t, 1234, dir.UID)
	assert.Equal(t, 2345, dir.GID)
	assert.Equal(t, os.ModeDir|os.ModeSetgid|0o750, dir.Mode)
	assert.Equal(t, hdr.AccessTime, dir.Atime)
	assert.Equal(t, hdr.ModTime, dir.Mtime)
	assert.Equal(t, map[string][]byte{"user.keep": []byte("one"), "user.old": []byte("old")}, dir.Xattrs)
	raw = memLayer(t, tarDentry{path: "app", ftype: tar.TypeDir, xattrs: map[string]string{"user.keep": "two"}})
	require.NoError(t, UnpackLayer(memRoot, bytes.NewReader(raw), opt))
	assert.Equal(t, map[string][]byte{"user.keep": []byte("two")}, m.Root().Children["app"].Xattrs)
}

func TestMemRootfsWhiteoutLinks(t *testing.T) {
	m := fseval.NewMemRootfs(memRoot, nil)
	opt := &UnpackOptions{FsEval: m}
	raw := memLayer(t, tarDentry{path: "dir/file", contents: "data"}, tarDentry{path: "link", ftype: tar.TypeLink, linkname: "dir/file"})
	require.NoError(t, UnpackLayer(memRoot, bytes.NewReader(raw), opt))
	root := m.Root()
	link := root.Children["link"]
	require.NotNil(t, link)
	assert.Same(t, link, root.Children["dir"].Children["file"])
	assert.EqualValues(t, 2, link.Nlink)
	assert.EqualValues(t, 3, root.Nlink)
	raw = memLayer(t, tarDentry{path: ".wh.dir"})
	require.NoError(t, UnpackLayer(memRoot, bytes.NewReader(raw), opt))
	assert.NotContains(t, root.Children, "dir")
	assert.EqualValues(t, 2, root.Nlink)
	assert.EqualValues(t, 1, link.Nlink)
	assert.Equal(t, "data", string(link.Data))
}

func TestMemRootfsParityWithDirRootfs(t *testing.T) {
	diskRoot := t.TempDir()
	m := fseval.NewMemRootfs(memRoot, nil)
	format := DirRootfs{MapOptions: MapOptions{Rootless: true}}
	for _, raw := range [][]byte{
		memLayer(t,
			tarDentry{path: "etc/a", contents: "original"},
			tarDentry{path: "etc/link", ftype: tar.TypeLink, linkname: "etc/a"},
			tarDentry{path: "etc/drop", contents: "drop"},
			tarDentry{path: "opt/old", contents: "old"},
			tarDentry{path: "empty", ftype: tar.TypeDir},
			tarDentry{path: "real", ftype: tar.TypeDir},
			tarDentry{path: "alias", ftype: tar.TypeSymlink, linkname: "real"}),
		memLayer(t,
			tarDentry{path: "etc/a", contents: "updated"},
			tarDentry{path: "etc/.wh.drop"},
			tarDentry{path: "opt/new", contents: "fresh"},
			tarDentry{path: "opt/.wh..wh..opq"},
			tarDentry{path: "alias/inside", contents: "via-symlink"}),
	} {
		require.NoError(t, UnpackLayer(diskRoot, bytes.NewReader(raw), &UnpackOptions{OnDiskFormat: format}))
		require.NoError(t, UnpackLayer(memRoot, bytes.NewReader(raw), &UnpackOptions{OnDiskFormat: format, FsEval: m}))
	}

	// Compare all paths, including empty directories, in both directions.
	disk := make(map[string]os.FileInfo)
	require.NoError(t, filepath.Walk(diskRoot, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(diskRoot, p)
		if err == nil {
			disk[rel] = fi
		}
		return err
	}))
	require.NoError(t, m.Walk(memRoot, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(memRoot, p)
		if err != nil {
			return err
		}
		other := disk[rel]
		require.NotNil(t, other, rel)
		delete(disk, rel)
		assert.Equal(t, other.Mode().Type(), fi.Mode().Type(), rel)
		if fi.IsDir() {
			if rel != "." {
				assert.Equal(t, other.Mode().Perm(), fi.Mode().Perm(), rel)
			}
			return nil
		}
		path := filepath.Join(diskRoot, rel)
		node := m.Root()
		for part := range strings.SplitSeq(rel, "/") {
			node = node.Children[part]
		}
		if fi.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, data, node.Data, rel)
			assert.Equal(t, other.Size(), fi.Size(), rel)
			assert.Equal(t, other.Mode(), fi.Mode(), rel)
		} else {
			link, err := os.Readlink(path)
			require.NoError(t, err)
			assert.Equal(t, link, node.Linkname, rel)
		}
		return nil
	}))
	assert.Empty(t, disk)
}

type testPayloadWriter struct {
	sink io.WriteCloser
	err  error
}

func (w testPayloadWriter) OpenPayload(string) (io.WriteCloser, error) { return w.sink, w.err }

type testPayloadSink struct {
	data               bytes.Buffer
	writeErr, closeErr error
	closes             int
}

func (s *testPayloadSink) Write(p []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	return s.data.Write(p)
}

func (s *testPayloadSink) Close() error {
	s.closes++
	return s.closeErr
}

func TestMemRootfsPayload(t *testing.T) {
	failure := errors.New("payload failure")
	raw := memLayer(t, tarDentry{path: "file", contents: "hello"})
	for _, tc := range []struct {
		name                        string
		openErr, writeErr, closeErr error
	}{
		{name: "plain"},
		{name: "open", openErr: failure},
		{name: "write", writeErr: failure},
		{name: "close", closeErr: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &testPayloadSink{writeErr: tc.writeErr, closeErr: tc.closeErr}
			m := fseval.NewMemRootfs(memRoot, testPayloadWriter{sink, tc.openErr})
			err := UnpackLayer(memRoot, bytes.NewReader(raw), &UnpackOptions{FsEval: m})
			if tc.openErr != nil {
				require.ErrorIs(t, err, failure)
				assert.Zero(t, sink.closes)
				assert.Empty(t, m.Root().Children)
				return
			}
			assert.Equal(t, 1, sink.closes)
			if tc.writeErr != nil || tc.closeErr != nil {
				require.ErrorIs(t, err, failure)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "hello", sink.data.String())
			info, err := m.Lstat(memRoot + "/file")
			require.NoError(t, err)
			assert.EqualValues(t, 5, info.Size())
			assert.Nil(t, m.Root().Children["file"].Data)
		})
	}
}

type discardSink struct{ io.Writer }

func (discardSink) Close() error { return nil }

// BenchmarkTarExtractorDirVsMemRootfs measures uncompressed layer extraction.
// Discard isolates metadata work. KeepBytes retains all regular file contents.
func BenchmarkTarExtractorDirVsMemRootfs(b *testing.B) {
	const numFiles = 4096
	entries := make([]tarDentry, 0, numFiles+16)
	for d := range 16 {
		entries = append(entries, tarDentry{path: fmt.Sprintf("dir_%02d", d), ftype: tar.TypeDir})
	}
	payload := strings.Repeat("x", 4096)
	for i := range numFiles {
		entries = append(entries, tarDentry{path: fmt.Sprintf("dir_%02d/file_%04d.txt", i%16, i), contents: payload})
	}
	raw := memLayer(b, entries...)
	format := DirRootfs{MapOptions: MapOptions{Rootless: true}}
	b.Run("DirRootfs_POSIX", func(b *testing.B) {
		for b.Loop() {
			root := b.TempDir()
			if err := UnpackLayer(root, bytes.NewReader(raw), &UnpackOptions{OnDiskFormat: format}); err != nil {
				b.Fatal(err)
			}
		}
	})
	for _, tc := range []struct {
		name   string
		writer fseval.PayloadWriter
	}{
		{"MemRootfs_Discard", testPayloadWriter{sink: discardSink{io.Discard}}},
		{"MemRootfs_KeepBytes", nil},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var m *fseval.MemRootfs
			for b.Loop() {
				m = fseval.NewMemRootfs(memRoot, tc.writer)
				if err := UnpackLayer(memRoot, bytes.NewReader(raw), &UnpackOptions{OnDiskFormat: format, FsEval: m}); err != nil {
					b.Fatal(err)
				}
			}
			count := 0
			for _, dir := range m.Root().Children {
				for _, file := range dir.Children {
					count++
					if file.Size != int64(len(payload)) || (tc.writer == nil && string(file.Data) != payload) {
						b.Fatal("incorrect payload")
					}
				}
			}
			require.Equal(b, numFiles, count)
		})
	}
}

func TestMemRootfsDiskOperations(t *testing.T) {
	root := filepath.Join(t.TempDir(), "unused")
	opt := &UnpackOptions{FsEval: fseval.NewMemRootfs(root, nil)}
	require.ErrorIs(t, UnpackRootfs(t.Context(), nil, root, ispec.Manifest{}, opt), internal.ErrUnimplemented)
	require.ErrorIs(t, UnpackManifest(t.Context(), nil, root, ispec.Manifest{}, opt), internal.ErrUnimplemented)
	assert.NoDirExists(t, root)
}

func TestMemRootfsRootlessDevice(t *testing.T) {
	m := fseval.NewMemRootfs(memRoot, nil)
	opt := &UnpackOptions{FsEval: m, OnDiskFormat: DirRootfs{MapOptions: MapOptions{Rootless: true}}}
	raw := memLayer(t, tarDentry{path: "device", ftype: tar.TypeChar})
	require.NoError(t, UnpackLayer(memRoot, bytes.NewReader(raw), opt))
	node := m.Root().Children["device"]
	require.NotNil(t, node)
	assert.True(t, node.Mode.IsRegular())
	assert.Zero(t, node.Size)
}

// SPDX-License-Identifier: Apache-2.0

package fseval

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vbatts/go-mtree"
	"golang.org/x/sys/unix"
)

// PayloadWriter receives regular-file byte payloads written into a MemRootfs
// without creating host filesystem files. OpenPayload gets the resolved path
// including the virtual root. Each call needs independent storage, as a hard
// link may keep an earlier payload alive after the path is overwritten.
type PayloadWriter interface {
	OpenPayload(path string) (io.WriteCloser, error)
}

// PayloadMetaProvider may be implemented by the io.WriteCloser returned from
// PayloadWriter.OpenPayload to attach caller-defined payload metadata (e.g.
// a storage offset) to the MemInode after Close. PayloadSize must report the
// logical number of bytes written, even if the stored data is compressed.
type PayloadMetaProvider interface {
	PayloadSize() int64
	PayloadMeta() any
}

// MemInode represents one in-memory filesystem inode inside MemRootfs.
type MemInode struct {
	ID           uint64
	Mode         os.FileMode
	UID          int
	GID          int
	Size         int64
	Atime, Mtime time.Time
	Dev          uint64
	Linkname     string
	Nlink        uint64
	Xattrs       map[string][]byte
	Children     map[string]*MemInode
	PayloadMeta  any
	Data         []byte
}

func (ino *MemInode) isDir() bool { return ino.Mode.IsDir() }

// MemRootfs implements FsEval, WriterCreator, and Lchowner purely in memory,
// delegating regular-file payload bytes to an optional PayloadWriter.
// It is intended for sequential layer extraction. Open and Create cannot
// return host file descriptors and fail with ENOTSUP. Use CreateWriter for
// regular files. Callers must not mutate the tree or access it concurrently.
type MemRootfs struct {
	// Umask filters permission bits on newly created directories. Explicit
	// directory headers override these permissions through Chmod.
	Umask os.FileMode

	rootPath string
	root     *MemInode
	pw       PayloadWriter
	nextID   uint64
}

// defaultUmask reads the Linux process mask without changing it for any
// goroutines creating files concurrently. Other systems have no portable
// read-only equivalent of umask(2).
func defaultUmask() os.FileMode {
	const fallback = 0o022
	if runtime.GOOS != "linux" {
		return fallback
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return fallback
	}
	for line := range strings.Lines(string(data)) {
		value, ok := strings.CutPrefix(line, "Umask:")
		if !ok {
			continue
		}
		mask, err := strconv.ParseUint(strings.TrimSpace(value), 8, 9)
		if err != nil {
			return fallback
		}
		return os.FileMode(mask)
	}
	return fallback
}

// NewMemRootfs creates an in-memory root filesystem rooted at rootPath.
// Umask defaults to the Linux process mask at construction, or 0022 when
// unavailable. Callers may set it explicitly before applying layers.
func NewMemRootfs(rootPath string, pw PayloadWriter) *MemRootfs {
	m := &MemRootfs{rootPath: filepath.Clean(rootPath), pw: pw, Umask: defaultUmask()}
	m.root = m.newInode(os.ModeDir | 0o755)
	return m
}

func (m *MemRootfs) newInode(mode os.FileMode) *MemInode {
	m.nextID++
	ino := &MemInode{
		ID:    m.nextID,
		Mode:  mode,
		Nlink: 1,
		Atime: time.Unix(0, 0),
		Mtime: time.Unix(0, 0),
	}
	if ino.isDir() {
		ino.Nlink = 2
		ino.Children = make(map[string]*MemInode)
	}
	return ino
}

// Root returns the root MemInode of the merged filesystem tree.
func (m *MemRootfs) Root() *MemInode { return m.root }

func (m *MemRootfs) splitRel(p string) ([]string, error) {
	cp := filepath.Clean(p)
	if cp == m.rootPath {
		return nil, nil
	}
	rel, err := filepath.Rel(m.rootPath, cp)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, &os.PathError{Op: "memrootfs", Path: p, Err: syscall.EINVAL}
	}
	return strings.Split(rel, string(filepath.Separator)), nil
}

func (m *MemRootfs) lookup(p string) (parent *MemInode, name string, node *MemInode, err error) {
	parts, err := m.splitRel(p)
	if err != nil {
		return nil, "", nil, err
	}
	if len(parts) == 0 {
		return nil, "", m.root, nil
	}
	cur := m.root
	for i := 0; i < len(parts)-1; i++ {
		if !cur.isDir() {
			return nil, "", nil, &os.PathError{Op: "lookup", Path: p, Err: syscall.ENOTDIR}
		}
		next, ok := cur.Children[parts[i]]
		if !ok {
			return nil, "", nil, &os.PathError{Op: "lookup", Path: p, Err: os.ErrNotExist}
		}
		cur = next
	}
	if !cur.isDir() {
		return nil, "", nil, &os.PathError{Op: "lookup", Path: p, Err: syscall.ENOTDIR}
	}
	leaf := parts[len(parts)-1]
	child, ok := cur.Children[leaf]
	if !ok {
		return cur, leaf, nil, &os.PathError{Op: "lookup", Path: p, Err: os.ErrNotExist}
	}
	return cur, leaf, child, nil
}

type memFileInfo struct {
	name string
	ino  *MemInode
}

func (fi memFileInfo) Name() string       { return fi.name }
func (fi memFileInfo) Size() int64        { return fi.ino.Size }
func (fi memFileInfo) Mode() os.FileMode  { return fi.ino.Mode }
func (fi memFileInfo) ModTime() time.Time { return fi.ino.Mtime }
func (fi memFileInfo) IsDir() bool        { return fi.ino.isDir() }

// archive/tar.FileInfoHeader uses this information to snapshot directory
// ownership before extracting children. A unix.Stat_t is ignored by tar.
func (fi memFileInfo) Sys() any {
	return &tar.Header{Uid: fi.ino.UID, Gid: fi.ino.GID, AccessTime: fi.ino.Atime}
}

// Stat_t field widths and signedness vary across Unix systems and architectures.
func setStatField[T ~uint16 | ~uint32 | ~uint64 | ~int32 | ~int64](dst *T, value uint64) {
	*dst = T(value)
}

func (fi memFileInfo) statT() unix.Stat_t {
	ino := fi.ino
	mode := uint32(ino.Mode.Perm())
	if ino.Mode&os.ModeSetuid != 0 {
		mode |= unix.S_ISUID
	}
	if ino.Mode&os.ModeSetgid != 0 {
		mode |= unix.S_ISGID
	}
	if ino.Mode&os.ModeSticky != 0 {
		mode |= unix.S_ISVTX
	}
	switch {
	case ino.Mode.IsDir():
		mode |= unix.S_IFDIR
	case ino.Mode&os.ModeSymlink != 0:
		mode |= unix.S_IFLNK
	case ino.Mode&os.ModeNamedPipe != 0:
		mode |= unix.S_IFIFO
	case ino.Mode&os.ModeCharDevice != 0:
		mode |= unix.S_IFCHR
	case ino.Mode&os.ModeDevice != 0:
		mode |= unix.S_IFBLK
	default:
		mode |= unix.S_IFREG
	}
	st := unix.Stat_t{
		Ino:  ino.ID,
		Uid:  uint32(ino.UID),
		Gid:  uint32(ino.GID),
		Size: ino.Size,
		Atim: unix.NsecToTimespec(ino.Atime.UnixNano()),
		Mtim: unix.NsecToTimespec(ino.Mtime.UnixNano()),
	}
	setStatField(&st.Nlink, ino.Nlink)
	setStatField(&st.Mode, uint64(mode))
	setStatField(&st.Rdev, ino.Dev)
	return st
}

// Open returns ENOTSUP because in-memory files have no host descriptor.
func (m *MemRootfs) Open(path string) (*os.File, error) {
	return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOTSUP}
}

// Create returns ENOTSUP. Use CreateWriter to write file contents.
func (m *MemRootfs) Create(path string) (*os.File, error) {
	return nil, &os.PathError{Op: "create", Path: path, Err: syscall.ENOTSUP}
}

// KeywordFunc returns the provided mtree function unchanged.
func (m *MemRootfs) KeywordFunc(fn mtree.KeywordFunc) mtree.KeywordFunc { return fn }

type memPayloadSink struct {
	ino *MemInode
	pw  io.WriteCloser
}

func (s *memPayloadSink) Write(p []byte) (int, error) {
	if s.pw == nil {
		s.ino.Data = append(s.ino.Data, p...)
		s.ino.Size = int64(len(s.ino.Data))
		return len(p), nil
	}
	n, err := s.pw.Write(p)
	s.ino.Size += int64(n)
	return n, err
}

func (s *memPayloadSink) Close() error {
	if s.pw == nil {
		return nil
	}
	if err := s.pw.Close(); err != nil {
		return err
	}
	if mp, ok := s.pw.(PayloadMetaProvider); ok {
		if size := mp.PayloadSize(); size != s.ino.Size {
			return fmt.Errorf("payload size %d does not match %d bytes written", size, s.ino.Size)
		}
		s.ino.PayloadMeta = mp.PayloadMeta()
	}
	return nil
}

// CreateWriter creates a new regular inode and opens its payload for writing.
func (m *MemRootfs) CreateWriter(path string) (io.WriteCloser, error) {
	parent, leaf, existing, err := m.lookup(path)
	if err != nil && (parent == nil || !errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	if parent == nil || (existing != nil && existing.isDir()) {
		return nil, &os.PathError{Op: "create", Path: path, Err: syscall.EISDIR}
	}
	var pw io.WriteCloser
	if m.pw != nil {
		pw, err = m.pw.OpenPayload(path)
		if err != nil {
			return nil, err
		}
		if pw == nil {
			return nil, errors.New("OpenPayload returned a nil writer")
		}
	}
	if existing != nil {
		existing.Nlink--
	}
	ino := m.newInode(0o644)
	parent.Children[leaf] = ino
	return &memPayloadSink{ino: ino, pw: pw}, nil
}

// Readdir lists the immediate children of a directory in lexical order.
func (m *MemRootfs) Readdir(path string) ([]os.FileInfo, error) {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return nil, err
	}
	if !node.isDir() {
		return nil, &os.PathError{Op: "readdir", Path: path, Err: syscall.ENOTDIR}
	}
	names := slices.Sorted(maps.Keys(node.Children))
	out := make([]os.FileInfo, 0, len(names))
	for _, k := range names {
		out = append(out, memFileInfo{name: k, ino: node.Children[k]})
	}
	return out, nil
}

// Lstat reports the named inode without following symlinks.
func (m *MemRootfs) Lstat(path string) (os.FileInfo, error) {
	_, leaf, node, err := m.lookup(path)
	if err != nil {
		return nil, err
	}
	if leaf == "" {
		leaf = filepath.Base(m.rootPath)
	}
	return memFileInfo{name: leaf, ino: node}, nil
}

// Lstatx returns a Unix stat record for the named inode.
func (m *MemRootfs) Lstatx(path string) (unix.Stat_t, error) {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return unix.Stat_t{}, err
	}
	return (memFileInfo{ino: node}).statT(), nil
}

// Readlink returns the unmodified target of a symbolic link.
func (m *MemRootfs) Readlink(path string) (string, error) {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return "", err
	}
	if node.Mode&os.ModeSymlink == 0 {
		return "", &os.PathError{Op: "readlink", Path: path, Err: syscall.EINVAL}
	}
	return node.Linkname, nil
}

// Symlink creates a symbolic link at path pointing to linkname.
func (m *MemRootfs) Symlink(linkname, path string) error {
	parent, leaf, existing, err := m.lookup(path)
	if err != nil && (parent == nil || !errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if existing != nil {
		return &os.PathError{Op: "symlink", Path: path, Err: os.ErrExist}
	}
	ino := m.newInode(os.ModeSymlink | 0o777)
	ino.Size = int64(len(linkname))
	ino.Linkname = linkname
	parent.Children[leaf] = ino
	return nil
}

// Link adds a directory entry for the existing target inode.
func (m *MemRootfs) Link(target, linkname string) error {
	_, _, tgtNode, err := m.lookup(target)
	if err != nil {
		return err
	}
	if tgtNode.isDir() {
		return &os.PathError{Op: "link", Path: target, Err: syscall.EPERM}
	}
	parent, leaf, existing, err := m.lookup(linkname)
	if err != nil && (parent == nil || !errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if existing != nil {
		return &os.PathError{Op: "link", Path: linkname, Err: os.ErrExist}
	}
	tgtNode.Nlink++
	parent.Children[leaf] = tgtNode
	return nil
}

// Lchown sets ownership without following symlinks. Negative IDs are ignored.
func (m *MemRootfs) Lchown(path string, uid, gid int) error {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return err
	}
	if uid >= 0 {
		node.UID = uid
	}
	if gid >= 0 {
		node.GID = gid
	}
	return nil
}

// Chmod sets permission and special bits on a resolved path.
func (m *MemRootfs) Chmod(path string, mode os.FileMode) error {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return err
	}
	if node.Mode&os.ModeSymlink != 0 {
		return nil
	}
	typeBits := node.Mode & (os.ModeDir | os.ModeNamedPipe | os.ModeDevice | os.ModeCharDevice | os.ModeSocket)
	permBits := mode & (fs.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	node.Mode = typeBits | permBits
	return nil
}

// Lutimes sets access and modification times without following symlinks.
func (m *MemRootfs) Lutimes(path string, atime, mtime time.Time) error {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return err
	}
	node.Atime = atime
	node.Mtime = mtime
	return nil
}

func unlinkSubtree(ino *MemInode) {
	if ino.isDir() {
		for _, ch := range ino.Children {
			unlinkSubtree(ch)
		}
		return
	}
	if ino.Nlink > 0 {
		ino.Nlink--
	}
}

// RemoveAll removes a subtree, retaining inodes linked from other paths.
func (m *MemRootfs) RemoveAll(path string) error {
	parent, leaf, node, err := m.lookup(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if parent == nil {
		// Removing root contents.
		unlinkSubtree(m.root)
		m.root.Children = make(map[string]*MemInode)
		m.root.Nlink = 2
		return nil
	}
	unlinkSubtree(node)
	if node.isDir() {
		parent.Nlink--
	}
	delete(parent.Children, leaf)
	return nil
}

// MkdirAll creates missing directories along path.
func (m *MemRootfs) MkdirAll(path string, perm os.FileMode) error {
	parts, err := m.splitRel(path)
	if err != nil {
		return err
	}
	mode := perm & (fs.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	mode &^= m.Umask.Perm()
	cur := m.root
	for _, seg := range parts {
		child, ok := cur.Children[seg]
		if !ok {
			child = m.newInode(os.ModeDir | mode)
			child.Mtime = time.Now().Round(0)
			child.Atime = child.Mtime
			cur.Children[seg] = child
			cur.Nlink++
		} else if !child.isDir() {
			return &os.PathError{Op: "mkdir", Path: path, Err: syscall.ENOTDIR}
		}
		cur = child
	}
	return nil
}

// Mknod records a special file with the Unix mode supplied by the extractor.
func (m *MemRootfs) Mknod(path string, mode os.FileMode, dev uint64) error {
	parent, leaf, existing, err := m.lookup(path)
	if err != nil && (parent == nil || !errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if existing != nil {
		return &os.PathError{Op: "mknod", Path: path, Err: os.ErrExist}
	}
	// Convert unix S_IF* bits in mode into Go fs.FileMode type bits when passed from TarExtractor.
	rawMode := uint32(mode)
	goMode := mode.Perm()
	switch rawMode & unix.S_IFMT {
	case unix.S_IFIFO:
		goMode |= os.ModeNamedPipe
	case unix.S_IFCHR:
		goMode |= os.ModeDevice | os.ModeCharDevice
	case unix.S_IFBLK:
		goMode |= os.ModeDevice
	default:
		if mode&os.ModeNamedPipe != 0 {
			goMode |= os.ModeNamedPipe
		}
		if mode&os.ModeCharDevice != 0 {
			goMode |= os.ModeDevice | os.ModeCharDevice
		} else if mode&os.ModeDevice != 0 {
			goMode |= os.ModeDevice
		}
	}
	if rawMode&unix.S_ISUID != 0 || mode&os.ModeSetuid != 0 {
		goMode |= os.ModeSetuid
	}
	if rawMode&unix.S_ISGID != 0 || mode&os.ModeSetgid != 0 {
		goMode |= os.ModeSetgid
	}
	if rawMode&unix.S_ISVTX != 0 || mode&os.ModeSticky != 0 {
		goMode |= os.ModeSticky
	}
	ino := m.newInode(goMode)
	ino.Dev = dev
	parent.Children[leaf] = ino
	return nil
}

// Llistxattr lists the extended attribute names in lexical order.
func (m *MemRootfs) Llistxattr(path string) ([]string, error) {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(node.Xattrs)), nil
}

// Lremovexattr removes a named extended attribute.
func (m *MemRootfs) Lremovexattr(path, name string) error {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return err
	}
	if _, ok := node.Xattrs[name]; !ok {
		return &os.PathError{Op: "lremovexattr", Path: path, Err: noXattr}
	}
	delete(node.Xattrs, name)
	return nil
}

// Lsetxattr stores a copy of an extended attribute value.
func (m *MemRootfs) Lsetxattr(path, name string, value []byte, flags int) error {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return err
	}
	if err := node.checkXattrFlags(path, name, flags); err != nil {
		return err
	}
	if node.Xattrs == nil {
		node.Xattrs = make(map[string][]byte)
	}
	node.Xattrs[name] = bytes.Clone(value)
	return nil
}

// Lgetxattr returns a copy of an extended attribute value.
func (m *MemRootfs) Lgetxattr(path, name string) ([]byte, error) {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return nil, err
	}
	v, ok := node.Xattrs[name]
	if !ok {
		return nil, &os.PathError{Op: "lgetxattr", Path: path, Err: noXattr}
	}
	return bytes.Clone(v), nil
}

// Lclearxattrs removes attributes except those selected by skipFn.
func (m *MemRootfs) Lclearxattrs(path string, skipFn func(xattr string) bool) error {
	_, _, node, err := m.lookup(path)
	if err != nil {
		return err
	}
	if len(node.Xattrs) == 0 {
		return nil
	}
	for k := range node.Xattrs {
		if skipFn != nil && skipFn(k) {
			continue
		}
		delete(node.Xattrs, k)
	}
	return nil
}

// Walk visits a subtree in lexical order without following symbolic links.
func (m *MemRootfs) Walk(root string, fn filepath.WalkFunc) error {
	_, leaf, node, err := m.lookup(root)
	if err != nil {
		return fn(root, nil, err)
	}
	if leaf == "" {
		leaf = filepath.Base(root)
	}
	var walkRec func(p, name string, ino *MemInode) error
	walkRec = func(p, name string, ino *MemInode) error {
		if err := fn(p, memFileInfo{name: name, ino: ino}, nil); err != nil {
			if errors.Is(err, filepath.SkipDir) && ino.isDir() {
				return nil
			}
			return err
		}
		if !ino.isDir() || len(ino.Children) == 0 {
			return nil
		}
		for _, k := range slices.Sorted(maps.Keys(ino.Children)) {
			child, ok := ino.Children[k]
			if !ok {
				continue
			}
			if err := walkRec(filepath.Join(p, k), k, child); err != nil {
				if errors.Is(err, filepath.SkipDir) {
					break
				}
				return err
			}
		}
		return nil
	}
	err = walkRec(root, leaf, node)
	if errors.Is(err, filepath.SkipAll) || errors.Is(err, filepath.SkipDir) {
		return nil
	}
	return err
}

var (
	_ FsEval        = (*MemRootfs)(nil)
	_ WriterCreator = (*MemRootfs)(nil)
	_ Lchowner      = (*MemRootfs)(nil)
)

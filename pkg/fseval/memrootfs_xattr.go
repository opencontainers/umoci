// SPDX-License-Identifier: Apache-2.0

//go:build !freebsd && !netbsd

package fseval

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const noXattr = unix.ENODATA

func (node *MemInode) checkXattrFlags(path, name string, flags int) error {
	_, exists := node.Xattrs[name]
	switch flags {
	case 0:
	case unix.XATTR_CREATE:
		if exists {
			return &os.PathError{Op: "lsetxattr", Path: path, Err: os.ErrExist}
		}
	case unix.XATTR_REPLACE:
		if !exists {
			return &os.PathError{Op: "lsetxattr", Path: path, Err: unix.ENODATA}
		}
	default:
		return &os.PathError{Op: "lsetxattr", Path: path, Err: syscall.EINVAL}
	}
	return nil
}

// SPDX-License-Identifier: Apache-2.0

//go:build freebsd || netbsd

package fseval

import "golang.org/x/sys/unix"

const noXattr = unix.ENOATTR

// The BSD implementation of unix.Lsetxattr ignores flags.
func (*MemInode) checkXattrFlags(string, string, int) error { return nil }

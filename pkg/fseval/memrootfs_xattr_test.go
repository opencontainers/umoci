// SPDX-License-Identifier: Apache-2.0

//go:build !freebsd && !netbsd

package fseval

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestMemRootfsXattrs(t *testing.T) {
	m := NewMemRootfs(".", nil)
	value := []byte("value")
	require.ErrorIs(t, m.Lsetxattr(".", "user.key", value, unix.XATTR_REPLACE), unix.ENODATA)
	require.NoError(t, m.Lsetxattr(".", "user.key", value, unix.XATTR_CREATE))
	require.ErrorIs(t, m.Lsetxattr(".", "user.key", value, unix.XATTR_CREATE), os.ErrExist)
	value[0] = 'b'
	actual, err := m.Lgetxattr(".", "user.key")
	require.NoError(t, err)
	assert.Equal(t, "value", string(actual))
	actual[0] = 'a'
	assert.Equal(t, "value", string(m.Root().Xattrs["user.key"]))
	require.NoError(t, m.Lsetxattr(".", "user.key", value, unix.XATTR_REPLACE))
	require.NoError(t, m.Lremovexattr(".", "user.key"))
	require.ErrorIs(t, m.Lremovexattr(".", "user.key"), unix.ENODATA)
}

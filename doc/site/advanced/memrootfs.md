+++
title = "Applying OCI Layers in Memory"
weight = 20
+++

Go applications that convert OCI images to another format can use
`fseval.MemRootfs` to avoid creating a temporary directory tree. The same
`TarExtractor` handles whiteouts, opaque directories and links for both
in-memory and disk extraction.

## Merge layers

Pass uncompressed tar streams in manifest order, starting with the base
layer. Reuse the filesystem and call `layer.UnpackLayer` once per layer so
that each layer has its own whiteout tracking state. The virtual root must
match the path passed to `NewMemRootfs`. It need not exist on the host.

```go
package converter

import (
    "io"

    "github.com/opencontainers/umoci/oci/layer"
    "github.com/opencontainers/umoci/pkg/fseval"
)

func merge(layers []io.Reader, store fseval.PayloadWriter) (*fseval.MemInode, error) {
    const root = "/rootfs"
    tree := fseval.NewMemRootfs(root, store)
    opts := &layer.UnpackOptions{FsEval: tree}
    for _, stream := range layers {
        if err := layer.UnpackLayer(root, stream, opts); err != nil {
            return nil, err
        }
    }
    return tree.Root(), nil
}
```

The caller opens and closes the streams, verifies digests and handles
decompression. Use the default `DirRootfs` mapping to retain numeric image
owners. Treat the resulting tree as read-only. Directory entries are in
`Children`, symlink targets are in `Linkname`, and hard links share the same
inode. To traverse in lexical order, use `tree.Walk` before returning the root.

## Directories without a tar header

When a layer contains `app/bin/tool` without entries for its parents,
`MemRootfs` creates missing directories with permissions `0777 &^ Umask`
and initializes their access and modification times to the creation time.
The virtual root starts at `0755`. A later directory header sets the exact
permissions and timestamps from the archive, even for an existing parent.

On Linux, `NewMemRootfs` reads the process umask once from `/proc/self/status`.
It defaults to `0022` on other systems or when the mask is unavailable.
For a fixed policy across hosts, set `tree.Umask` before applying any layers.
This setting only affects newly created directories. The in-memory backend
does not inherit default ACLs from the host filesystem.

## Choose where to store file contents

Passing a nil store keeps regular file bytes in `MemInode.Data`. This can
consume memory proportional to the unpacked image. For large images,
implement `PayloadWriter.OpenPayload` to stream file contents to your own
storage. The extractor closes each writer before applying file metadata.
`Size` counts logical bytes accepted by the writer, including when the
writer implements only `io.WriteCloser`.

A writer implementing `PayloadMetaProvider` can associate a storage offset
or other reference with `MemInode.PayloadMeta` after a successful close.
`PayloadSize` must equal the logical byte count. A mismatch fails extraction.
Allocate a separate record on each open, even for a repeated path. Another
hard link can still refer to the earlier record. The caller owns cleanup
of unreferenced records and any partial output after extraction errors.

Use one goroutine per tree. This backend supports `UnpackLayer` and
`NewTarExtractor`. The higher-level `UnpackRootfs` and `UnpackManifest`
functions require an on-disk root and reject a custom `FsEval`.

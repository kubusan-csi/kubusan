# KubuSAN e2e tests

`run.sh` runs the tests in `t/` against a fresh kcli VM cluster or an
existing cluster (`--use external`); see `run.sh --help` and
`docs/3-development.md`.

## File system types (ext4 / xfs)

Filesystem-mode tests create their PVCs through `ksan-create-fs-volume`
(`lib/test-utils.sh`), which picks the StorageClass like this:

| Environment | StorageClass used |
|---|---|
| (nothing) | `kubusan-$mode` — ext4 (the driver default) |
| `KUBUSAN_FSTYPE=xfs` | `kubusan-xfs`, created on demand if missing, with `csi.storage.k8s.io/fstype: xfs` on the same volume group as `kubusan-$mode` |
| `KUBUSAN_FS_SC=<name>` | the named class verbatim (escape hatch) |

So the whole Filesystem area — `fs-mount-rwo`, `fs-resize-rwo`,
`fs-resize-offline`, `snapshot-fs` — can be replayed for any file
system type without duplicating tests:

```console
$ KUBUSAN_FSTYPE=xfs tests/run.sh ... suite tests/t/fs-resize-rwo.sh tests/t/snapshot-fs.sh
```

Constraints to know:

* `mkfs.xfs` refuses to format volumes below 300 MiB; the fs tests use
  512Mi+ under `KUBUSAN_FSTYPE=xfs` for that reason.
* `snapshot-fs.sh` restores while the source volume is still mounted,
  which on xfs only works because the driver regenerates the file
  system UUID of clone/restore copies on first staging.
* RWX is a block-volume feature; there are no Filesystem RWX tests
  because mounting one non-clustered file system from several nodes at
  once is not a supported configuration (see the support matrix in
  `docs/1-getting-started.md`).

A documented StorageClass example for xfs lives in
`deploy/kubernetes/examples/storage-class-xfs.yaml`.

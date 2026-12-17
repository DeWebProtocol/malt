# Workspace synchronization

A working tree belongs to a specific Bucket and writable branch. Use a
different branch and a separate directory for a second working tree.
Configure the format when creating the Bucket. Ordinary UnixFS uses Flat
by default and also supports Rooted. An explicitly encrypted Bucket uses
Flat and requires the desktop backup keyring.

```sh
malt bucket create documents
malt backup bind ~/Documents --bucket documents
malt daemon start
malt backup schedule set documents --watch --every 30s
malt backup schedule list
```

Use an empty branch for a fresh binding. For existing data, restore the
branch to a separate directory with `malt restore --bucket documents
--branch main ./restored` and inspect the files first. The CLI pins the
layout and encryption mode locally. A different remote format or a
missing required key stops the operation. An ordinary Bucket maps one
entire directory at the root. Encrypted plans can bind multiple directories. Encrypted manifests and
keys are branch-specific. Copying a branch pointer to an encrypted Root
does not re-encrypt it for another branch. Use the original branch to
restore that snapshot. To start another encrypted working tree, bind
a separate directory to an empty branch or a new encrypted Bucket.

## Local operations

```sh
malt workspace status documents
malt workspace fetch documents
malt workspace commit documents -m "Edit notes"
malt workspace push documents
```

- Status compares the working tree with the local index. Paths are relative
  to a binding ID. Check `malt backup list` for the corresponding directory.
- Fetch updates the remote tracking reference and records an observation.
  It leaves the working tree, accepted Root and edit base unchanged.
- Commit records the index, local blocks, locally computed authentication
  candidates and signed publication request. The first publication
  initializes the workspace online, including the signing author.
  Subsequent commits can be made offline with the device key. A plan
  holds one unpublished commit at a time. A later edit stays in the working
  tree until the next commit.
- Push publishes that frozen commit. A retry after a lost response uses
  its original parent, signature and operation ID. Publishing requires
  the authenticated author of the commit. An acknowledged remote change
  can still await local acceptance.
- `malt backup` and `malt sync` combine these steps. A scheduled backup
  only publishes. Enabling watch replaces the one-way schedule for the
  selected plan. Both scheduled modes can publish an existing pending commit.

The local index includes filenames, file metadata and plaintext content
identifiers. Ordinary UnixFS snapshots stage plaintext. Encrypted plans stage
ciphertext for publication. Protect the device, including the state directory
and any recovery and conflict copies.

## How watch handles changes

The daemon reads schedules every five seconds and coalesces local
filesystem events. A change can bring forward the next successful interval.
The default remote polling interval is 30 seconds and the minimum is five.
A continuously watched, unchanged workspace can check the remote Head
without rereading every local file. A remote change requires a fresh scan.
A poll after five minutes without a scan rechecks the tree. Missed events,
watch errors or a tree exceeding the watch limit fall back to full scans.

A scan computes local CIDs from pinned file contents. Publishing a changed
ordinary UnixFS tree still builds the full candidate. When checking out
an ordinary Bucket, a local file or chunk can satisfy a required block read
only after its bytes match the authenticated CID. Remote proofs and
directory metadata are still needed.

A new remote Root requires explicit acceptance. Inspect `malt root list`
and confirm the exact CID using a trusted source. A locally verified
candidate uses `malt root accept <alias> <cid>`. A recorded observation uses
`malt root accept-observed <alias> <cid>`. The daemon never grants trust.
If the accepted Root changed before local edits were committed, preserve
those edits outside the working tree and compare against a separate restore.
Never point the edit base at the new Root just to unblock publication.

Checkout stages and verifies the target tree, rechecks acceptance under
the trust lock and updates changed paths. An unchanged Root requires no
checkout. Local volumes need hard-link support to install files exclusively.
Displaced originals remain in a sibling `.malt-previous-*/previous/`
directory. Concurrent writes can stop checkout and leave additional
recovery copies in a sibling staging directory. These files are plaintext.
Close applications using the old files and inspect the recovered versions
before removing them. No automatic deletion policy covers these copies.

## Branches and conflicts

Two edits based on the same version can produce a preserved branch.
When the remote Root is accepted, watch can reconcile independent paths
using the common base, preserved local commit and accepted remote version.
The client publishes the combined tree as a signed update to that remote
parent. The original local branch remains available. A server-generated
merge is a separate operation.

If paths conflict, run `malt conflict list` and inspect the reported
`base`, `local`, `remote` and `merged` directories. The editable copy
includes independent changes from both sides and starts with the local
choice at conflicting paths. Resolve those paths in `merged` before running `malt conflict resolve documents --manual`. A changed
remote revision blocks a stale manual resolution. Keep your work and
compare it with a fresh restore. Use `--keep-local` or `--keep-remote`
only when intentionally choosing one complete version. The CLI can also
request three-way reconciliation with `malt sync documents --merge`.
If the chosen tree cannot be staged, correct the local files and rerun
sync. The recorded parent stays fixed across a restart.

Repeated failures double the retry interval up to five minutes. Intervals
longer than five minutes stay unchanged. Local notifications respect the
backoff. Reconfiguring the schedule resets it. To stop future polls or
switch to one-way backup, use the appropriate command below.

```sh
malt backup schedule remove documents
malt backup schedule set documents --every 6h
```

# Workspace synchronization

A working tree belongs to a specific Bucket and writable branch. Use a
different branch and a separate directory for a second working tree.
Configure the format when creating the Bucket. Ordinary UnixFS uses Flat
by default and also supports Rooted. An explicitly encrypted Bucket uses
Flat and requires the desktop backup keyring.

```sh
malt bucket create documents
malt backup bind ~/Documents --bucket documents --preview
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
directory at the root. Encrypted plans can bind multiple directories.
Encrypted manifests and keys are branch-specific. Copying a branch
pointer to an encrypted Root does not re-encrypt it for another branch.
Use the original branch to restore that snapshot. To start another
encrypted working tree, bind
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
- Fetch updates all remote tracking refs and records the selected branch as
  an observation. It leaves the working tree, accepted Root and edit base
  unchanged. The top-level `revision` belongs to the selected branch.
  `refs.revision` covers the entire Bucket, including named and conflict
  branches. A new conflict can change only the latter.
- Commit records the index, local blocks, locally computed authentication
  candidates and signed publication request. The first publication
  initializes the workspace online, including the signing author.
  Subsequent commits can be made offline with the device key. A plan
  holds one unpublished commit at a time. A later edit stays in the working
  tree until the next commit.
- Push rechecks local ignore rules and publishes the frozen commit without
  rebuilding it. A retry after a lost response uses
  its original parent, signature and operation ID. Publishing requires
  the authenticated author of the commit. An acknowledged remote change
  can still await local acceptance. The client normally refreshes all
  refs from the Push response. It fetches them separately if the response
  lacks a usable snapshot. If `push.fetch_error` is present,
  repeat `malt workspace fetch <plan>` to refresh the last snapshot. The
  acknowledged Push remains complete.
- `malt backup` and `malt sync` combine these steps. A scheduled backup
  only publishes. Enabling watch replaces the one-way schedule for the
  selected plan. Both scheduled modes can publish an existing pending commit.

The local index includes filenames, file metadata and plaintext content
identifiers. Ordinary UnixFS snapshots stage plaintext. Encrypted plans stage
ciphertext for publication. Protect the device, including the state directory
and any recovery and conflict copies.

## Ignore rules and review

Use `backup bind --preview` with the source directory and Bucket to inspect
the selection before creating a branch or registering the binding. Each
binding has its own rule root. Rules filter **new local paths** in both
ordinary and encrypted workspaces. The MALT index determines which paths
are already tracked, independently of Git. Adding an ignore pattern never
removes a tracked file from the next version. Deleting a tracked file on
disk still counts as a deletion.

### Where rules come from

`malt init` creates an editable global file at `~/.malt-client/ignore`.
It excludes common operating system files, Office owner files and Vim
swap files. An existing empty file disables those defaults. If the default
file is missing, the same built-in patterns apply. A missing custom file
stops the scan. Use `malt workspace ignore reset --global` to replace the
configured file with the defaults after confirmation.

To adjust the defaults, merge these fields into the existing `workspace`
object in `~/.malt-client/config.json`. Keep the global file outside all
bindings. Its path must be absolute or start with `~/`.

```json
{
  "ignore": {
    "global_file": "~/.malt-client/ignore",
    "gitignore": true,
    "stignore": true,
    "maltignore": true
  },
  "watch": {
    "debounce": "2s",
    "stability_interval": "1s",
    "stability_checks": 2,
    "delete_delay": "5s"
  }
}
```

A matching inclusion or exclusion in a higher row takes precedence.
Unmatched paths fall through to the next row.

| Source, highest first | Scope | Pattern order |
| --- | --- | --- |
| Local plan override | All bindings of this plan on this device | Last match |
| `.maltignore` | Project directory and descendants | Closest file, last match |
| `.stignore` | Binding root only | First match |
| `.gitignore` | Project directory and descendants | Closest file, last match |
| Global file | All local plans using this configuration | Last match |

An untracked root `.stignore` stays local when enabled. If already tracked,
it follows the same explicit untracking process. Project `.gitignore`
and `.maltignore` files can travel with other tracked files. MALT protects
its keys and runtime state separately. An inclusion cannot override those
protections.

For example, a project can keep one useful log while skipping dependency
trees. Put the following in `.maltignore`.

```gitignore
node_modules/
*.log
!reports/final.log
```

- Git-style patterns support `*`, `?`, character classes, `**`, a leading
  `/` for a path relative to the rule file, trailing `/` for directories
  and `!` for exceptions. An excluded parent blocks exceptions inside it
  in the same Git-style source. MALT reads rule files directly. It does
  not consult Git's index or global excludes, or implicitly skip `.git/`.
- Global and plan rules use the same syntax as `.maltignore`, including
  `(?i)` for case-insensitive matching. A project `.maltignore` can also
  use `#include`.
- In `.stignore`, put exceptions first. For example, place `!keep.log`
  before `*.log`. A trailing slash matches directory contents. The matcher
  supports `//` comments, `(?i)`, alternatives such as `*.{log,tmp}` and
  `#include`. The `(?d)` prefix emits a warning and grants no permission to
  delete local files.
- Use UTF-8 regular files. Resolve `#include` paths from the including file
  without absolute paths, `..` or symlinks. Included patterns keep the
  top-level file's matching base. A missing, circular or duplicate include
  within a ruleset stops the scan. The per-binding limits are 8 MiB of
  rule files, 32,768 patterns, 8,192 bytes per line and 32 include levels.

### Inspect and approve a rule change

```sh
malt workspace ignore list documents
malt workspace ignore add documents 'scratch/'
malt workspace ignore check documents scratch/notes.txt
malt workspace ignore preview documents
```

`add` appends a device-only override. `check` reports the winning rule,
the tracking state and the effective result. For a multi-directory
plan, pass `--binding` with a binding ID from `malt backup list`. Use a
binding-relative path. A fully excluded subtree can be skipped when no
tracked paths or exceptions require traversal. The preview counts each
skipped directory once and excludes its contents from the byte totals.
Rules in a skipped directory are never read. Put exceptions in an ancestor
that the scan visits.

Review any changes and warnings before allowing publication. Once the
recorded rule digest changes, even after a comment edit or a project
rule arriving from another device, the client waits for local approval.
Use the current preview's `digest` value in place of `DIGEST` and retry
the original operation after approval.

```sh
malt workspace ignore approve documents DIGEST
```

Approval is local to the plan. A stale digest requires a new preview.
**Approval also permits publication of an existing frozen commit exactly
as signed.** It cannot remove content from that commit. If the pending
snapshot contains files you no longer want to publish, leave it unapproved.

To stop tracking a file or directory, first add and approve a matching
rule. With an otherwise clean working tree and no pending commit, run
`malt workspace ignore untrack documents scratch/notes.txt --yes`. Use
`--binding` for a plan with multiple directories. The entire selected
path must be excluded. This creates a signed local commit and keeps the
local copy. Publishing with `malt workspace push documents` or a schedule
removes the path from the shared version. Other devices can receive that
deletion. Earlier snapshots still contain the path.

Ignore rules do not filter a remote restore. Checkout keeps ignored local
files in place, including their containing directories when needed. If an
incoming path would overwrite ignored data or replace its parent with a
file, checkout stops. Move the local data to a safe location or reconcile
the paths before retrying.

## How watch handles changes

The daemon reads schedules every five seconds. With `--watch` it coalesces
local filesystem events and subscribes to Bucket changes over SSE. A new
revision can bring forward the next sync, including after reconnect.
Notifications already covered by a completed sync can be skipped. Neither
local nor remote events bypass failure backoff. Periodic checks continue
even when the stream is unavailable. The default polling interval is
30 seconds and the minimum is five.
A continuously watched, unchanged workspace can check the remote Head
without rereading every local file. A remote change requires a fresh scan.
A poll after five minutes without a scan rechecks the tree. Missed events,
watch errors or a tree exceeding the watch limit fall back to full scans.

Before staging a new snapshot, the client checks changed paths over a
shared interval. The defaults allow two seconds for events to settle,
sample changes twice at one-second intervals and give deletions five
seconds to reappear. This helps with editors that replace a file by
renaming a temporary copy. A file that changes identity, size or
modification time during staging can require a fresh scan. A pause in
writes cannot guarantee that an application has finished saving.

A stable document can be published while it is open. A corresponding
Office `~$` or LibreOffice `.~lock.…#` file can postpone an incoming
replacement or deletion. This hint applies only to this device. Close
the document and retry. If the application crashed, check for a stale
owner file first. MALT never uses it as a cross-device lock.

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
parent. An automatic or manual merge keeps paths tracked by either parent.
New files created while editing the merge result are subject to the local
ignore rules. The original local branch remains available. A server-generated
merge is a separate operation.

The `checkout_pending` flag in workspace status means the client still
needs to reconcile a server merge or a newer tip observed alongside the
Push receipt with the working tree. Review and accept the observed Root, then run
`malt sync <plan>` or let watch finish the checkout. If the Root matches
the local snapshot, only the branch base needs to advance. Otherwise the
client compares the published local index, current files and verified
incoming tree. Independent edits made after the commit remain dirty for
the next commit. Overlapping edits stop checkout and leave the files in
place. Save a separate copy of those edits and compare with a fresh restore
before retrying. A one-way backup cannot install an outstanding merge.
If the client stops after installing files, the committed installation
record identifies the exact index to resume from. Edits made before the
next sync, including undoing an incoming change, stay local.

Watch checks the Bucket revision even if main has not moved. When a device
comes back online, the next successful poll refreshes the cached branches.
Use `malt workspace fetch <plan>` for an immediate refresh. Both
`malt workspace status <plan>` and `malt conflict list` read the last
snapshot offline. The `remote_conflict_branches` list can include branches
from other devices and preserved versions after local resolution. Only a
local conflict stash can be resolved in this working tree.

If paths conflict locally, run `malt conflict list` and inspect the reported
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

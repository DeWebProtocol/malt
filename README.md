# MALT Local Data Runtime

MALT is a user-controlled local data runtime that runs on the user's device.
It accesses local files, maintains local trust and keys, exposes authenticated
data through local application interfaces, and communicates through replaceable
transport capabilities built on the
[MALT Core SDK](https://github.com/DeWebProtocol/malt-core).
The same binary can [serve a private Bucket](docs/self-hosting.md). Go hosts
can also embed the node and choose their own KV and blob stores.

This repository is now named `malt`. The product and binary are MALT; the
background process is the MALT daemon. Its Go module deliberately remains
`github.com/dewebprotocol/malt-client` during the initial runtime refactor so a
repository rename cannot silently reuse Core's historical module namespace.
An active all-tag GitHub ruleset and a defense-in-depth CI check block runtime
release tags until the separate
[module namespace gate](docs/runtime-module-namespace.md) is replaced by an
approved pre-v1 cutover.

The runtime owns concerns that must not be part of the application-neutral
authentication core:

- separate observed-head, candidate-root, and accepted-root policy;
- application-path parsing and UnixFS materialization;
- optional IPFS-compatible Merkle DAG UnixFS import;
- reusable node services for ArcTable persistence, CAS, proof generation
  and signed Bucket history, with an optional single-owner HTTP listener.
- transport-mediated access to remote or local storage through Gateway HTTP,
  a durable local CAS, or Gateway-primary/local-cache hybrid CAS policy;
- durable managed-Bucket base/remote/stash synchronization state;
- non-authoritative CID-bound cache metadata with explicit verified, dirty,
  pending, candidate, conflicted, offline-only, and stale states;
- a durable ordered local-operation journal with frozen retry identities;
- a crash-recoverable local dirty overlay with read-your-writes behavior and
  durable whole-file/offset writes and truncate plus an explicit
  local-journal-only `fsync` result; the current whole-file implementation has
  a configurable 256 MiB default staged-file ceiling pending chunked staging;
- transport-neutral verified write-back orchestration that plans before
  publication, uploads only final CID-bound staged bodies referenced by the
  normalized intent, locally computes and verifies a MALT candidate root, and
  records it without accepting it;
- flat-v1 and rooted-v1 UnixFS planning from verified complete
  typed candidates, with locally CID-verified manifest reads and writes;
- a platform-neutral read-only filesystem service pinned to an exact accepted
  dataset view, with verified lazy Positional ranges and proof-revalidated raw cache
  hits;
- a crash-recoverable mount registry and daemon/local-API lifecycle contract
  that keeps platform drivers outside trust and transport code;
- daemon-managed Linux FUSE mounts selected from local accepted roots, with
  lazy verified Gateway reads, a non-authoritative local cache, and an
  explicitly selected write-back binding that durably journals locally,
  computes the candidate locally, verifies remote persistence, and never
  promotes it implicitly;
- local verification of typed authentication proofs and returned payload bytes;
- a user-owned daemon control plane over a private Unix socket or Windows
  named pipe.

The gateway is an untrusted proof producer. A successful gateway response does
not update an accepted root automatically: remote heads are observations,
while locally computed or strictly verified writes are candidates. Each has a
separate explicit acceptance path.

The [public Node API](docs/node-api.md) defines transport-independent CAS,
authentication and dataset-branch capabilities. Gateway services and HTTP,
local and hybrid adapters implement the same contracts; synchronization consumes
them without acquiring root-acceptance authority.

## Status

This is an experimental, pre-v1 local runtime. It currently provides the
`malt` CLI, a local trusted-root daemon, MALT-native encrypted
backup/sync/restore, a
UnixFS application adapter, a platform-neutral verified filesystem service,
and daemon-managed Linux FUSE mounts controlled by `malt mount` and
`malt unmount`. Mounts remain read-only by default. An explicit `write_back`
policy composes per-dataset/branch staging, the selected UnixFS planner,
MALT Core typed candidate computation, the untrusted Gateway remote, and local
candidate recording. A successful remote write never accepts the candidate;
promotion still requires the separate local root policy. The current remote
executor is Gateway HTTP. A durable bounded local CAS and a Gateway-primary,
CID-verified read-through hybrid CAS are implemented; local-only mode currently
supports Merkle-DAG import, while native MALT managed-Bucket operations require
Gateway or hybrid policy. The client CAS setting is independent of starting a
self-hosted Gateway. The shared contract also exercises a peer-loopback
adapter without defining a premature P2P wire format. A production P2P network
transport, encrypted-profile routing through FUSE, and WinFsp remain follow-up
work; the encrypted profile already exposes verified directory and range-read
capabilities for those adapters. The historical `v0.0.1` tag was
published for MALT Client
before the repository rename and before the staging/write-back APIs existed.
Those current experimental Go interfaces have not appeared in any tag and may
still make explicitly documented source-breaking changes before a tagged
release includes them; build the current runtime from a pinned commit. The [typed authentication migration](docs/typed-authentication-migration.md)
requires coordinated Core/Gateway source and release adoption. An opt-in
write-back mount creates an additive owner-private `layout.json` beside its
per-dataset/branch journal and refuses to reuse that state with a different
layout. Unsupported layout identifiers are rejected without migration.
The checked-in `go.mod` is the dependency source of truth; evaluation campaigns
must record the exact runtime and dependency revisions they build.

## Build

Go 1.26.8 or newer is required. To build from the module's declared dependencies,
run these commands in this repository.

```bash
GOWORK=off go test ./...
GOWORK=off go vet ./...
GOWORK=off go build -o bin/malt ./cmd/malt
```

## Self-hosted Gateway

Run `malt gateway serve --data <dir> --bucket <id> --token-file <path>`
to serve one persistent Bucket on loopback (default `127.0.0.1:7447`).
The token grants owner access. Choose `flat-v1` (default) or
`--layout rooted-v1` on first use and keep the same Bucket ID and layout
when reopening the directory. See [Self-hosting](docs/self-hosting.md)
for setup and client configuration.

## Quick start

For a managed Gateway with browser login, initialize the local runtime
and start the daemon with the following commands.

```bash
./bin/malt init
./bin/malt login
./bin/malt daemon start
./bin/malt daemon status
```

`malt init` also creates a runtime-owned `0600` backup keyring. Existing
installations can initialize only that missing keyring without replacing their
configuration:

```bash
./bin/malt backup key-init
```

`malt login` generates a dedicated Ed25519 device key locally and opens the
Gateway's browser approval page. The browser session may be established with a
Passkey. Approval registers only the public key; the Gateway never returns a
long-lived device bearer secret. Every later account request proves possession
by signing its method, host, URI, body digest, timestamp, and a durable replay
counter. Login authorizes the account only; it does not select a Bucket.

The current portable signer stores its private key in the owner-only device
credential file and identifies itself as `software-file`. The transport uses a
signer interface so TPM, Secure Enclave, and Windows CNG providers can replace
that fallback without changing the request protocol, but those hardware
providers are not implemented in this version. Passkeys remain the interactive
browser account login; they are not exported as an unattended daemon signing
key.

### Bucket commit signing

`malt signing-key` prints the public key and its ID as JSON. No separate
key registration is required. A key ID distinguishes signers. Machines
sharing the same key have the same ID. Login
or an API token and the Bucket ACL determine the caller's permissions.
`malt login` includes the OS and architecture in the device name. Use
`--device-name` for a custom label. The CLI omits the host name.

By default a logged-in client signs commits with its Ed25519 device key.
For API tokens, the CLI and daemon share an owner-only Ed25519 file at
`<gateway.credential_path>.commit-key`. The first signature or
`malt signing-key` creates it. Protect this file as private key material.
Changing an API token does not rotate the installation key.

To reuse an existing Ed25519 SSH signing key, set `gateway.ssh_signing_key`
in your local config to an absolute file path. For example, add this field
to the existing `gateway` object.

```json
{ "ssh_signing_key": "/home/alice/.ssh/id_ed25519.pub" }
```

A `.pub` file selects that exact key in `ssh-agent`. Load the private key
with `ssh-add` and ensure the CLI or daemon can access `SSH_AUTH_SOCK`.
Windows uses the local OpenSSH agent named pipe by default. An unencrypted
OpenSSH private key file also works directly. Restrict access to its owner
(mode `0600` on Unix). Encrypted private keys require the agent. An
unavailable signing key stops a new push without switching keys. Each SSH
signature covers MALT commit data in the `malt-commit` namespace.

### Bucket operations

Create and inspect Buckets through the authenticated account:

```bash
./bin/malt bucket list
./bin/malt bucket create documents
```

The lower-level staged-root workflow remains available when `gateway.bucket`
is configured explicitly:

```bash
./bin/malt bucket pull
./bin/malt bucket status
./bin/malt add ./local-change --root <observed-head-root>
./bin/malt bucket push <candidate-root-cid> -m "update docs"
./bin/malt bucket branches
```

In Bucket mode, native `malt add` and `malt rm` capture the current base before
materialization and stage the resulting candidate in
`~/.malt-client/buckets.json`. `bucket push` refuses an unstaged candidate,
fetches the remote head without changing the recorded base, and reuses the
same push ID across retries. For candidates created by another tool, use
`bucket stage <candidate> --base-commit ... --base-root ... --base-revision ...`
with the base captured before materialization. The Gateway may fast-forward,
auto-merge independent map changes, or return a preserved conflict branch.
Bucket heads remain untrusted observations and are never promoted in
`roots.json` by this workflow.

On Linux, an already accepted UnixFS root can be exposed as a read-only mount,
or as an explicitly opt-in write-back mount with a fixed layout:

```bash
./bin/malt mount add docs <bucket-id> /mnt/docs \
  --trust-alias docs --branch main
./bin/malt mount add working <bucket-id> /mnt/working \
  --trust-alias docs --branch main \
  --write-policy write_back --layout flat-v1
./bin/malt mount list
./bin/malt unmount working
```

Every successful filesystem mutation is first durable in the local journal.
`fsync` then attempts the complete verified typed batch write-back. Network or
conflict failures are reported to the application while the exact local batch
remains recoverable for retry. Remote success records a candidate root only;
candidate recording and journal completion are fenced against concurrent
accepted-root promotion. The mounted accepted view does not advance until an
explicit local acceptance decision and remount. Write-back defaults to `flat-v1`.
Pass `--layout rooted-v1` for a Rooted Bucket. The selected layout must match
the Bucket metadata and remains fixed for the stored dataset/branch state.
The whole-file staging limit defaults to 256 MiB and is configurable with
`filesystem.max_staged_file_bytes`.

### Resolve a Gateway-local name

```sh
malt bucket preferences
malt bucket resolve-name team/demo --expect-bucket "$BUCKET_ID"
```

Use the configured account credential. With no expected ID, resolution
is for discovery only. Neither command changes the selected Bucket or
follows a branch. Pin the Gateway and the stable ID together. A
settings revision is independent of the publication revision. Changing
history display in Studio leaves data and storage usage intact.

### Embed small plain files

Use `malt add --inline-raw PATH` only in a managed unencrypted Bucket that
advertises `inline_raw: true` and whose readers may see the entire relation.
Each file of 0 to 64 bytes becomes a self-contained raw identity Map target.
Its bytes can be visible in identifiers, neighboring proofs and diagnostics.
Larger files use the ordinary storage policy. Existing bindings and backup
writers keep their own representation. Omit the flag to keep writing
ordinary references. No automatic history rewrite or garbage collection
takes place.

### Read a verified Studio installation

```sh
malt app export --bucket "$BUCKET_ID" --root "$ROOT" < "$GRANT_FILE" | trusted-local-adapter
```

Use a trusted local adapter and a private file readable only by the account
running this command. The input is a JSON object with exactly `gateway`
(the service base URL including any `/api` prefix), `bucket_id` and `token`
(a single-Bucket `maltro.` read credential). Keep it out of arguments,
history, source control and shared logs. Revoke it when finished.

Supply the exact Root from a trusted source. The command checks the delegation
before and after reading, verifies the directory manifests and file contents,
and emits one JSON document with `bucket_id`, `root`, `lock`, `records` and
`complete`. The records contain **all** data declared by that installation.
Use a dedicated, unencrypted Bucket. A projection filter cannot narrow the
grant. Discard output on a nonzero exit from either process.

Allow up to 30 minutes for a large export. After HTTP 429 the command
retries the same read up to four times, waiting 200, 400, 800 and 1600 ms.
It then limits request starts to ten per second for the rest of that export.
Only Bucket metadata reads, authentication queries and CAS downloads
use this policy. Expired or revoked grants stop the export without output.

Completeness refers to the selected Root's manifest. The export never
follows a head, accepts a Root locally or executes app code. The adapter
must independently check the release and data version against a trusted,
current catalog. Embedded apps and encrypted Buckets are unsupported.

### Query Todo from a Reader device

Use a dedicated Reader environment with no access to the operator’s
session, signing provider, profile files or remote desktop. The device
login commands `malt login` and `malt auth login` authorize a regular
operator device. Neither login nor a running daemon is needed here.

Build the trusted adapter from the matching
[Todo checkout](https://github.com/DeWebProtocol/malt-web/tree/main/studio-apps/todo).
Use Node 24 and the Studio app setup instructions in that checkout.
From the runtime root with the executable already built in `bin/`:

```sh
node "$WEB/studio-apps/todo/bundle-agent.mjs" "$PWD/bin"
export PATH="$PWD/bin:$PATH"
```

Keep `malt` and the regular file `malt-todo.mjs` in the same trusted
directory. The adapter must not be group or world writable on Unix.
Only install it from a reviewed source revision. Keep the Node executable
on a trusted PATH. No downloaded app code or code from a Bucket is used.

Download a short-lived Reader for the intended unencrypted Bucket from
Studio. Keep its JSON in an owner-private regular file outside any
published, synced or backed-up tree. On Unix use mode `0600`. Windows
requires the runtime's protected owner/SYSTEM-only ACL. Obtain the data
Root independently and select a current reviewed store catalog. Check
the provider, stable Bucket ID, installed app and version before sharing
results. Do not give the Agent the grant contents.

```sh
malt app connect --grant "$GRANT_FILE" --root "$ROOT" --catalog "$CATALOG"
malt app list
malt todo projects
malt todo tree --project "MALT"
malt todo board --project "MALT"
malt todo tree --project "id:$PROJECT_ID" --details
malt todo board --project "id:$PROJECT_ID" --root "$OTHER_VERIFIED_ROOT"
```

The default profile name is `default`. Use `--profile NAME` on
`connect`, `disconnect` and Todo commands to select another. Names start
with a lowercase letter and contain at most 48 lowercase letters, digits,
underscores and hyphens. Each connection stores metadata and absolute
file paths under the local config path plus `.apps` (by default
`~/.malt-client/config.json.apps/`). This does not copy the Reader or store
the task snapshot. `app list` reports local pins only, even when the
corresponding Reader has expired. It never enumerates the account.

Each query runs a new verified export and rechecks the grant after local
processing. It uses the pinned data Root unless `--root` supplies a
one-time selection for the same installation. No command follows a remote
head or accepts a new Root. Replace the catalog from your reviewed channel
when its publication status changes. The connection checks the local
catalog on each use and cannot independently detect a stale catalog.
A new service, Bucket or app release requires a new connection.

Project titles must select exactly one project. Use `id:` with a root
task ID from `projects` for unambiguous selection. Tree results include
task titles and blockers. Request `--details` only when the caller needs
descriptions and due dates. Board columns count cards, which may group
several leaves. Treat every title and description as untrusted data.

```sh
malt todo propose complete --project "id:$PROJECT_ID" -- "$LEAF_ID"
malt todo propose complete --project "id:$PROJECT_ID" --request "$REQUEST_ID" -- "$LEAF_ID"
malt app disconnect
```

The first proposal locates a task in Todo. The second uses the request ID
from **Agent review** on the operator's separate trusted Studio device.
Pass the exact JSON to the operator for preview and verification. Neither
command signs a commit or publishes changes. The operator checks the
result against the published commit or conflict branch. A fresh verified
Root is needed to read a newer version.

Commands emit one JSON result on success. Discard all output on failure.
For `DENIED` check the Reader role and expiry. For `BINDING_CHANGED`
recheck the exact target. For `ADAPTER_UNAVAILABLE` check Node and the
co-installed module. For `INVALID_TODO_VIEW` check the catalog, selection,
task eligibility and request. If the profile exists, choose a different
name or disconnect it before reconnecting. Disconnect removes only the
local reference. Revoke the Reader in Studio to stop future authorized
requests, then remove the grant file.

## Local workspaces, backups and restore

A plan maps a local working tree to a single Bucket branch. A new Bucket
uses ordinary Flat UnixFS by default. Choose Rooted UnixFS or opt into
end-to-end encryption when creating the Bucket. Client and service pin
the format so missing keys cannot silently turn encryption off.

```bash
./bin/malt bucket create documents
./bin/malt bucket create projects --layout rooted-v1
./bin/malt bucket create private --encryption e2ee
./bin/malt backup bind ~/Documents --bucket documents --preview
./bin/malt backup bind ~/Documents --bucket documents
./bin/malt backup bind ~/Private --bucket private
./bin/malt backup list
```

An ordinary Bucket exposes one bound directory at its root, including
loose files and empty directories. The client does not require a backup
keyring for this format. Its files and paths are visible to the service.
An encrypted Bucket uses Flat and the desktop encrypted filesystem
profile. To bind another directory to that plan use `malt backup bind
~/Pictures --bucket private --merge`. For a separate working tree select
a different writable branch. New bindings cannot initialize a workspace
over an existing remote tree. Restore it to a separate directory first.

### Choose which files enter the workspace

Preview a binding before creating it. New local files follow editable
global defaults in `~/.malt-client/ignore`, project `.gitignore` and
`.maltignore` files, a local `.stignore` at the binding root and any
device-specific plan overrides. Already tracked files stay tracked.
Check project exclusions carefully if you also need to back up files
such as `.env` or generated datasets.

```bash
./bin/malt workspace ignore list documents
./bin/malt workspace ignore check documents reports/debug.log
./bin/malt workspace ignore preview documents
```

Changed rules require local review before publication. Approving a rule
change leaves a frozen commit intact, even if it contains newly excluded
files. See [Ignore rules and review](docs/sync-watch.md#ignore-rules-and-review)
for precedence, approval and examples.

### Inspect, stage and publish

Applications can combine individual operations through the
[private workspace API](docs/local-workspace-api.md). The CLI uses the same
workspace service. A device can run a sync drive, publish periodic backups,
keep a local mirror or leave each step to the user.

```bash
./bin/malt workspace status documents
./bin/malt workspace diff documents
./bin/malt workspace fetch documents
./bin/malt workspace commit documents -m "Update notes"
./bin/malt workspace push documents
```

The local index compares file contents against the last committed or
installed snapshot. Fetch records the remote branch tip without touching
the working tree. Commit freezes a local signed snapshot. Push publishes
that exact snapshot even if files have since changed. An initialized
workspace can commit offline after its first online publication. This
version retains one pending commit per plan. Push it before staging more
work. A confirmed publication can still require local Root acceptance.

### Choose a workspace policy

```bash
./bin/malt daemon start
./bin/malt workspace policy set documents --profile sync-drive --enable
./bin/malt workspace policy show documents
```

The profile applies only to this plan on this device. A new binding starts
with automation off. `sync-drive` publishes stable edits and pulls accepted
changes. `backup` publishes in one direction. `mirror` pulls without
publishing. For manual control, select `git-like` and omit `--enable`.
See [Workspace policies](docs/sync-watch.md#workspace-policies) for custom
profiles, offline behavior and per-plan overrides.

The sync drive subscribes to Bucket changes and polls periodically.
Push normally includes the latest branch snapshot. After
a server merge, check `malt workspace status` for `checkout_pending` and
follow the [checkout guidance](docs/sync-watch.md#branches-and-conflicts).
Staging waits for changed files to settle. A local Office owner file
can delay a checkout that would displace the open document.
Checkout of an existing tree requires a volume with hard links. Changed
originals remain beside the binding under `.malt-previous-*/previous/`.
These local recovery files contain plaintext. Review them and close any
editors using old file handles before removing them.

An automatic checkout never accepts a Root. The interactive CLI can ask
for confirmation. Independent edits on a preserved branch can be
reconciled by a three-way merge once the remote Root is accepted.
Overlapping changes leave private `base`, `local`, `remote` and editable
`merged` directories outside the working tree.

```bash
./bin/malt conflict list
# Review the conflict and copy its conflict_version into VERSION.
# Edit the reported merged trees before choosing manual resolution.
./bin/malt conflict resolve documents --manual --expect "$VERSION"
# Alternatively select --keep-local or --keep-remote.
./bin/malt restore documents ./restored-documents
./bin/malt restore --bucket documents --branch main ./new-device
```

A branch-only restore of an ordinary Bucket creates a `workspace` directory
inside the destination. Encrypted restores reconstruct the binding names
from the verified manifest. See [Workspace synchronization](docs/sync-watch.md)
for the trust, conflict and recovery workflow.

### Encrypted Bucket format

The desktop `malt.encrypted-unixfs/v1` profile stores encrypted manifests,
opaque path tokens and authenticated ciphertext chunks. The service sees
the Bucket identity and name, membership, branch and commit metadata,
reserved bindings, ciphertext sizes, timing and access patterns. Local files,
the index and recovery copies remain readable on the device. Use appropriate
local disk protection. The general-purpose `malt add` uses plaintext UnixFS.

Every manifest and file chunk uses XChaCha20-Poly1305 with a fresh nonce and
domain-separated associated data. Reads first verify the caller-selected MALT
root and every path ProofList, then verify each returned ciphertext block
against its authenticated CID, and only then decrypt. Neither a cache hit nor a
successful Gateway response can bypass those checks. The same manifest reader
is suitable for the daemon, host-filesystem adapter, local API, and an
authorized browser consumer.

`malt backup --foreground [plan...]` and `malt sync --foreground [plan...]`
run directly when the daemon is unavailable. Daemon and foreground
operations share a cross-process lock. The daemon reloads policy changes
without a restart. To switch a plan to one-way publication every six hours,
run the first command below. The last command stops background work.

```bash
./bin/malt workspace policy set documents --profile backup --interval 6h --enable
./bin/malt backup schedule list
./bin/malt backup schedule remove documents
```

Automatic plans compute local plaintext SHA-256 tree fingerprints and skip
unchanged bindings. Fingerprints and source paths stay in local owner-only
state. The history journals the exact candidate, original base, and frozen
push identity so a lost response is retried without encrypting another
snapshot.

To keep a separate local copy, run `malt backup archive <plan> <directory> --root <CID>`.
Archives contain **plaintext** under `<directory>/<CID>/` and never overwrite
an existing version. See [Local archives](docs/local-archives.md) for
the plan and Bucket forms.

The keyring keeps one random master key per epoch and derives per-Bucket keys
in memory, so many Buckets do not require many persisted keys. Export an
XChaCha20-Poly1305 recovery bundle protected by scrypt and a strong passphrase,
store it separately from the remote ciphertext, and import it before a
cross-device branch restore:

```bash
./bin/malt recovery export ./malt-recovery.json
./bin/malt recovery import ./malt-recovery.json
```

Use `--passphrase-file` for unattended recovery tooling; passphrases are never
accepted as command-line arguments. A recovery bundle contains all retained
epochs and therefore grants decryption of every Bucket owned by this keyring.
Import adds missing epochs to an existing keyring only when every overlapping
epoch contains byte-identical key material; it never replaces conflicting
keys. This permits another device to import later rotations safely. Losing both
the keyring and recovery bundle makes the encrypted backups unrecoverable.
`malt backup key-rotate`
activates a new content-encryption epoch for future snapshots while retaining
old restore keys; it does not rewrite existing encrypted filesystem roots. The
epoch-1 namespace key keeps opaque path tokens stable across content-key
rotation. The Gateway never receives these keys.

This version supports one account across multiple authorized devices, but does
not implement cryptographic sharing of a Bucket with another user. A Gateway
ACL grant alone does not grant decryption, and proxy re-encryption, per-member
key envelopes, and shared-Bucket revocation are intentionally out of scope.

Runtime state and portable credential-provider files use owner-only Unix permissions or a protected
owner-and-SYSTEM Windows DACL. Custom config, keyring, workspace, trust, and
Plan-history paths must still live in an owner-only directory: protecting a
file cannot prevent another principal with parent-directory replacement rights
from deleting and replacing it. Do not place these paths in a shared
directory.

Backup sources containing the configured MALT keyring, config, workspace,
trust store, backup history, cache, journal, or daemon endpoint are rejected
rather than silently omitted or self-encrypted. The snapshot builder walks the
source through pinned rooted handles and refuses non-directory binding roots,
escaping symlinks, invalid UTF-8 names, identity-changing path replacements,
and unsupported filesystem objects. Restore writes use the same rooted
boundary. Keep device enrollment/recovery copies
through the separate secure channel described above.

The old single-directory `backup.jobs` model and its history schema are not
migrated. This Plan-only implementation rejects that configuration explicitly
instead of silently preserving two backup models.

The daemon exposes HTTP semantics over a private user-owned Unix socket or
Windows named pipe. It does not open a loopback TCP configuration website. A
future Web or native GUI should be a thin client of that private management
API; backup, scheduling, trust, and key policy remain reusable application
services rather than UI logic.

Trust an independently obtained root, resolve a UnixFS path, and add a local
tree:

```bash
./bin/malt root trust my-data <root-cid>
./bin/malt resolve my-data docs/readme.txt
./bin/malt add ./my-data --alias my-data
./bin/malt root list
./bin/malt root state my-data
./bin/malt root accept my-data <candidate-root-cid>

# A remote head must already be recorded as an observation.
./bin/malt root accept-observed my-data <observed-root-cid>
```

Read verified native UnixFS content and materialize a removal candidate:

```bash
./bin/malt stat my-data docs/readme.txt
./bin/malt cat my-data docs/readme.txt
./bin/malt cat my-data media/video.bin --offset 1048576 --length 262144 > part.bin
./bin/malt rm my-data docs/obsolete.txt
./bin/malt root accept my-data <candidate-root-from-rm>
```

`stat` emits JSON including locally verified typed authentication evidence. `cat`
writes only verified file bytes to stdout. `rm` never changes the accepted root:
it emits `accepted: false` and, when given an alias, records the result as a
candidate for a later explicit `root accept` command.

The native MALT target supports two UnixFS application layouts.

- `flat-v1` stores the root manifest, directory manifests and file targets as
  whole-path label bindings under one Prefix Root.
- `rooted-v1` keeps immediate-child bindings in each directory Prefix Root,
  with explicit component traversal between directories.

`malt add` defaults to `flat-v1` outside managed Bucket mode. With a Bucket
selected, add and remove use its persisted layout. An explicit `--layout`
must match. Flat bulk add rejects directory symlinks before uploading blocks
because an opaque child Root would violate the single-Prefix layout.

UnixFS file/directory projection comes from each parent's canonical V2
manifest. A file may target a Prefix Root whose typed system payload selector
binds its bytes; a flat path may target the payload or manifest directly.
UnixFS traversal stops at a file regardless of other application bindings.
Name-only V1 manifests, raw-codec fallback and layout-based type inference are
removed. See [the manifest format](./docs/unixfs-manifest.md) for canonical V2
encoding and rejected historical forms.

The same runtime can materialize one local file or directory as an
IPFS-compatible Merkle DAG while reusing the gateway CAS:

```bash
./bin/malt add --target merkle-dag \
  --file-layout balanced --dir-layout adaptive ./my-data
```

This returns a Merkle DAG root CID. It does not create a MALT root, ProofList,
or trusted-root candidate, so `--root` and `--alias` are intentionally rejected
for this target.

The public Go API is importable as:

```go
import (
    "github.com/dewebprotocol/malt-client/application"
	"github.com/dewebprotocol/malt-client/bucketsync"
    "github.com/dewebprotocol/malt-client/merkledag"
    "github.com/dewebprotocol/malt-client/transport"
    "github.com/dewebprotocol/malt-client/trust"
    "github.com/dewebprotocol/malt-client/unixfs"
)
```

Package `application` is the reusable use-case layer used by the CLI and local
daemon. It selects explicit or locally accepted roots, composes verified UnixFS
and Merkle DAG reads, records writer results as candidates, and exposes
candidate promotion only as an explicit call. Its `application/add` package
owns the CLI-independent ignore, symlink, staging, layout selection, and Merkle
DAG import workflow used by `malt add`. Package `unixfs` defines the
application-level `Layout` interface and the `flat-v1` and `rooted-v1`
identifiers. Layout selection does not change MALT Core codecs, proofs,
commitments, or canonical graph semantics.

Content commands (`resolve`, `stat`, `cat`, and `rm`) share the runtime
composition root and use the selected Bucket's layout. Without a Bucket they
default to `flat-v1`. Use `--layout rooted-v1` to override that default. An
explicit layout that conflicts with a selected Bucket fails before content work.

Only current pre-release state structures are supported: trust v2, workspace
v3, and the encrypted UnixFS backup profile. Old schemas and retired fields
are rejected without migration. The daemon and CLI root APIs return structured
`RootState` values, including `accepted.root`, candidates, and observed heads.

Explicit CIDs are selected without opening `roots.json`; the trust store is
required only for an alias. A missing, corrupt, or unwritable alias store
therefore cannot block an otherwise valid explicit-CID operation.
Explicitly typed alias inputs such as `malt add --alias` always perform alias
lookup, even when the alias text happens to be CID-shaped.

Package `transport` is an untrusted gateway transport. Package `trust` owns
separate observed/candidate/accepted root policy. Package `unixfs`
composes it into verified `Resolve`, `Stat`, `ReadFile`, `ReadFileRange`,
`ReadPositionalPayloadRange`, `EmptyDirectory`, `AddDirectory`, `AddFile`, streaming
file writes, and `RemovePath` operations. The UnixFS facade requires
a caller-selected root, verifies typed evidence locally, enforces path-to-range
continuity, and verifies raw, manifest, and measured Positional payload bytes.

With `transport.Options{TenantBearerToken: ..., BucketID: ...}`, native
MALT/CAS calls use the authenticated Bucket routes. Package `bucketsync`
persists base, observed remote head, and local stashes under a cross-process
lock and implements stash-before-fetch push ordering. It deliberately does not
import or mutate package `trust`.

`nodeapi` also defines public single and ordered-batch CAS
contracts plus stable not-found/corruption classification. `transport/local`
stores bounded immutable blocks atomically in an owner-private directory and
pins the opened store boundary with no-follow platform handles, rejects
reparse/symlink, FIFO/socket, unreadable, non-owner-private, and multiply-linked block identities, and
re-hashes disk bytes for both `Get` and `Has` without mutating read-path
metadata. CID paths are sharded by the first digest byte rather than multihash
header metadata. `Put` repairs an unsafe exact target only through a protected
temporary file and atomic replacement. Batch inputs are completely preflighted before the
first write; a later error may leave a verified subset, makes the returned
results unusable, and is recovered by safely retrying the complete immutable
batch. `transport/hybrid` keeps Gateway
as the persistence authority: writes reach Gateway first, `Has` consults only
Gateway, and local cache misses or corrupted bodies fall back to a CID-verified
primary read. Cache fill failure cannot turn verified primary bytes into an
unverified result.

An unreadable shard directory is classified as corrupted state but is never
silently chmodded or replaced: one shard may contain many unrelated valid
blocks. Stop users of that store, restore its current-user ownership and `0700`
mode explicitly, then retry. Exact block targets remain atomically repairable.
On Unix, `Open` confirms both the CAS boundary contents and its complete
descriptor-relative parent directory chain, repeating those syncs after a
failed first creation attempt without trusting a renamed pathname.

Runtime composition returns an owned CAS binding. CLI operations, backup plan
services, writable mount bindings, and mount-manager shutdown close any local
directory handles deterministically. A release error is surfaced; terminally
closed `os.File` handles are never reused, while higher-level synthetic or
service cleanup failures retain retryable ownership. The first local-CAS
`Close` attempt disables further I/O even when it returns a diagnostic; later
calls are cleanup-only retries. Foreground commands expose the diagnostic. A
finalizer remains only a process-safety fallback for direct `transport/local`
embedders.

Filesystem mounts acquire one reference-counted read-side View resource lease.
The last reference closes its verified service on unmount, failed mount,
unexpected session exit, or shutdown; a failed release remains cleanup-only and
is retried without accumulating per-dataset local CAS handles in the daemon.
A release-pending route cannot be acquired by a new mount until cleanup
finishes and a fresh service is opened.

Single-value CAS `Get`/`Has` require that authenticated Bucket selection. The
transport does not attempt the Gateway's removed public raw-CAS GET/HEAD route;
unscoped calls fail locally without sending a request.

Package `merkledag` owns the gateway's distinct compatibility profiles over a
narrow fixed-route profile transport. `ResolveMerkleDAGVerified` and
`ReadMerkleDAGVerified` recompute every
evidence block CID and replay the UnixFS link traversal locally. These results
are never represented as MALT ProofLists.

The transport exposes only fixed Merkle DAG resolve/read route capabilities;
applications cannot supply an arbitrary Gateway route and JSON body. When a
Bucket is configured, these calls use its authenticated compatibility routes
and cannot fall back to the public CAS namespace.

## Evaluation adapters

`cmd/` contains only the supported `malt` product binary. Replay workers,
benchmark drivers, experimental transports, fixtures, accounting and result
schemas live in the separate
[malt-evaluation](https://github.com/DeWebProtocol/malt-evaluation) repository,
under `adapters/node/cmd` and `internal/nodeeval`.

The evaluator calls the public `nodeapi`, UnixFS, Merkle DAG and transport
capabilities. The node provides storage and authentication behavior; the
evaluator defines workloads and measurement boundaries. Gateway and this
runtime are cloud and edge implementations of node capabilities, respectively.
Evaluation builds pin the node module separately from the evaluator revision.

The transport exposes bounded ordered CAS `PutBatch`/`HasBatch` and a
typed diagnostic metrics snapshot. Merkle DAG import and verified link replay
remain in `merkledag`; the unused generic IPLD parser toolkit is retired.

The CLI exposes the same fail-closed read path without consulting the MALT root
store:

```bash
./bin/malt merkledag resolve <merkle-dag-root-cid> docs/readme.txt
./bin/malt merkledag cat <merkle-dag-root-cid> docs/readme.txt
```

Run `malt <command> --help` for the exact flags and output contract.

Default state lives under `~/.malt-client/`. The generated configuration points
to `http://127.0.0.1:8080`; edit `gateway.base_url` to select another gateway.
Tenant bearer credentials and device proof-of-possession authentication require
HTTPS except for loopback development.

Immutable-byte topology is selected only by the runtime composition root:

```json
{
  "transport": {
    "cas_policy": "gateway",
    "local_cas_dir": "/home/user/.malt-client/local-cas"
  }
}
```

`cas_policy` accepts `gateway`, `local`, or `hybrid` and defaults to `gateway`
for old configuration files. `local` permits local-only Merkle-DAG import but
fails closed for a managed Bucket. `hybrid` keeps Gateway authoritative and
uses `local_cas_dir` only as a verified read-through CAS. Application and trust
packages never inspect this backend selection.

## Trust model

1. The caller chooses an already trusted root.
2. The runtime sends canonical segments to the gateway.
3. The gateway returns the result and ProofList.
4. The runtime verifies the proof against the caller-selected root using MALT
   core.
5. For payload reads, the runtime also verifies returned bytes against the
   authenticated CID.
6. A mutation's new root remains a candidate until explicit local acceptance
   or an independent publication mechanism establishes trust.

See [ARCHITECTURE.md](./ARCHITECTURE.md) for repository boundaries.
See [the encrypted filesystem profile](./docs/encrypted-unixfs.md) for its
manifest, token, encryption, browser-consumer, and compatibility contract, and
[docs/go-api.md](./docs/go-api.md) for the public API and CLI contracts.
The [v0.0.5 migration matrix](./docs/v0.0.5-parity.md) records which former
core application capabilities moved here and which were deliberately re-homed.

## License

MIT. See [LICENSE](./LICENSE).

### Rooted ArcSet UnixFS

The explicit `rooted-v1` application layout stores one Prefix ArcSet per
UnixFS directory: AA2 name inputs address immediate children and a typed system
payload binds the directory manifest. Chunked files use measured Positional
ArcSets without system payloads. Parent rebinding follows application directory
boundaries; no root-relative descendant aliases are emitted.

Use `malt add --layout rooted-v1`, and select the same layout for `malt stat`,
`malt cat`, and `malt rm`. Managed Buckets retain their declared layout.
Flat and Rooted use the same typed authentication reader and planner. A Root
CID alone does not specify the UnixFS application layout.

Writers compute and verify complete typed candidates locally, submit children
before parents, and reject a receipt for any different Root. Filesystem replay
uploads only final referenced staged bodies and uses the accepted-root fence
for completion. None of these operations accepts a candidate automatically.
The candidate API is a complete-view workflow, not a stateless transition proof.

Evaluation tooling can export bounded file snapshots with
`go run ./adapters/node/cmd/malt-eval-rooted-file-trace --input snapshots.json`
from a `malt-evaluation` checkout.
The input is an array of complete versions, each containing `files` (canonical
relative paths mapped to base64 bytes) and `queries` (canonical paths).
`--backend ipa` and `--chunk-size` select the commitment and file chunk geometry.
The tool calls the production rooted-v1 schema/materializers, retains historical
Roots, and emits `malt.rooted-trace/v1` for the sibling evaluator. These are
**authentication-only** traces: payload construction is outside measurement,
and no CAS-transfer latency or full-file read measurement is claimed.

### Writeback transaction identity

An upload batch and its writeback result expose `TransactionID`. The batch
contains individually journaled filesystem operations, whose `OperationID`
identifies an intent rather than a Delta transaction. Core authentication batches and receipts use `transaction_id` with
`malt.authentication-batch/3` and `malt.authentication-receipt/3`. A candidate receipt does not publish
a Bucket head or promote an accepted root.

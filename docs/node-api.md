# Public Node API

`github.com/dewebprotocol/malt-client/nodeapi` defines the transport-independent
service contract shared by the local runtime and Gateway. A consumer selects
narrow capabilities instead of depending on an HTTP client or one large Node
interface. Core remains the authority for authentication semantics and types.

```mermaid
flowchart TD
    application[Application / CLI / sync] --> api[Public nodeapi capabilities]
    api --> local[Local or hybrid implementation]
    api --> rpc[RPC client adapter]
    rpc --> network[HTTP today / other RPC adapters later]
    network --> service[Gateway node services]
    embedded[In-process Gateway caller] --> service
    service --> core[Core authentication engine]
    service --> store[Gateway persistence and managed policy]
```

## Contract

| Capability | Operations | Meaning of success |
| --- | --- | --- |
| `CAS` | `Put`, `PutWithCodec`, `Get`, `Has` | Immutable bytes and write identities are CID-bound |
| `BatchCAS` | Ordered `PutBatch`, `HasBatch` | The same CAS semantics; optional batching |
| `Authentication` | `Authenticate` | Untrusted Core evidence for the caller's exact request |
| `AuthenticationWriter` | `AuthenticationCandidate`, `MaterializeAuthentication` | Local candidate for the exact Root, delta transport over HTTP |
| `AuthenticationBatch` | `MaterializeAuthenticationBatch` | Core receipt for the exact dependency-ordered batch |
| `DatasetBranch` | `DatasetBinding`, `ObserveHead`, `ApplyCandidate` | Untrusted branch observations and explicit publication results |

A successful pointer result is non-nil. Candidate schema validation and Root
identity checks happen before writes or before returning a candidate. They do
not replace cryptographic verification of exported state or query evidence.
Authentication values and receipts use Core's existing `protocol` types.

The HTTP client submits only `r0`, `r1` and `delta` to
`POST /v1/authentication/updates`. Use `Client.SubmitUpdate` with the selected
base, locally computed Root and Core delta when those are already available.
An undefined base is encoded as an empty string for creation. For a batch,
`POST /v1/authentication/update-batches` carries the transaction ID, expected Core digest and
ordered per-object triples inside `delta`. The client checks the exact
Core receipt against its local batch before accepting the acknowledgement.

For callers using the candidate interface, the transport compares original
bindings with the selected base. A cold `GET /v1/authentication/updates/{root}`
returns all original bindings as insertions from an empty base. The client
recomputes the Root before use. Derived node vectors stay local. The cache
only accelerates diffs and never serves as evidence of remote durability.
Payload bytes continue to use CAS. Deploy the Gateway update routes before
upgrading clients. There is no fallback to full candidate uploads.

Services honor context cancellation before effects. CAS `Get` returns
caller-owned bytes, binds them to the requested CID, and reports missing blocks
with `ErrNotFound`; corrupted bytes or write identities report
`ErrCorruptedBlock`. Batch results retain input order and validated statuses.
CAS batch failure may leave a verified subset stored, so callers retry the
complete immutable batch. A materialization receipt does not promise replication
or a transaction spanning payloads, authentication state, and publication.

`DatasetBranch` is bound to one dataset and normalized branch. Applications use
`NormalizeApplyRequest`, `ValidateObservedHead`, and `ValidateApplyResult` to
check identity and result relationships. Base commit, root and non-zero revision
must be supplied together. Operation IDs bind retries to the same request.
Branch normalization is idempotent: `heads/topic` selects the logical branch
`topic`, while `heads/heads/topic` selects the distinct logical branch
`heads/topic` and retains its full selector through binding, transport and
validation. Adapters must not strip the namespace from a normalized selector.
`MergePolicy: "preserve"` retains a stale candidate on a conflict branch without
asking the service to compute a merged Root. A `branched` result is a successful
conflict-preservation outcome; the HTTP adapter maps it to status 409.

## Ownership and adapters

The contract lives above Core in the runtime module, whose current module name
remains `github.com/dewebprotocol/malt-client`. Gateway imports only `nodeapi`
from this module in production. It retains its own storage, scope lifecycle,
managed authority, quotas, and versioning implementation. No repository cycle
or Gateway dependency is introduced into the local runtime.

Gateway's `internal/runtime` implements authentication and CAS execution.
`internal/nodeservice` applies managed Bucket authority, payload ownership,
metadata entitlement, and branch publication independently of HTTP. Its bound
capabilities receive an already authenticated principal and recheck permissions
and lifecycle on every operation; their constructors are not authentication
endpoints. HTTP retains credential decoding, origin checks, wire limits,
serialization, and status/header mapping. Operator/evaluation capabilities and
Merkle DAG compatibility stay separate from the public native Node API.

`transport.Client` implements the same public contracts over current Gateway
HTTP routes. `transport/local` and `transport/hybrid` implement CAS, and
`bucketsync` consumes `DatasetBranch` directly. Application-specific narrow
interfaces can remain smaller than these public capabilities when appropriate.
No compatibility alias remains at `transport/capability` or
`transport/capabilitytest`; source consumers migrate to `nodeapi` and
`nodeapi/nodetest` together with the matching Gateway revision.

The reusable `nodetest.RunCAS`, `RunAuthentication`, and `RunDataset` suites run
against real in-process Gateway services and the HTTP client. The CAS suite
also covers local and hybrid implementations. These tests check publication
separation, local proof verification, exact identities, retries, cancellation,
caller-owned results, and stale-writer conflict preservation.

## Synchronization and local trust

Synchronization orchestrates Node API calls. Payload upload, candidate
materialization, branch publication, observation, and local acceptance remain
separate stages. Existing `bucketsync` persists the base, pending operation and
remote observation; `trust` alone decides local acceptance. Neither an in-process
call nor a remote success is a trust shortcut.

This refactor establishes the common service boundary. It does not add a
CouchDB-compatible protocol, WebSocket or gRPC transport, a full autonomous local
authentication store, or a new replication engine. Current local-only execution
provides CAS; native backup/mount/write-back still compose Gateway or hybrid
capabilities. New local executors and network transports can implement the same
contracts without changing Core or synchronization's authority over local roots.

## Local authentication computation

The narrow `AuthenticationBuilder`, `AuthenticationUpdater` and
`AuthenticationSnapshot` ports let an in-process node build original state,
apply Core's checked `authentication.Delta`, and return a Root-checked input
snapshot without exporting complete authentication vectors on every mutation.
Gateway's public native storage service implements them. They introduce no HTTP
update endpoint, publication permission or portable transition proof. Callers
across a trust boundary verify returned state/proofs with Core at their selected
Root. UnixFS owns projection and file encoding; node implementations own durable
relations and reconstructible caches.

### Signed publication

Every Gateway push carries a client-signed commit. Direct Node API callers
use `nodeapi.SignApply` for native Ed25519 or `nodeapi.SignApplyWithSigner`
for an external `nodeapi.CommitSigner`. The HTTP adapter obtains the author
and merge key from the authenticated Bucket signing-info endpoint. It uses
`Options.CommitKey` for a stable Ed25519 identity, `Options.OpenCommitSigner`
for an on-demand signer, or an ephemeral per-client key if both are omitted.
A signer error stops the push. Bucket sync freezes the signed object alongside
the pending operation before sending it. A retry of that object needs no
access to the old signing key. Raw adapter users can call `PrepareCommit` and
retain the resulting object. The Gateway only signs automatic two-parent
merges, always using native Ed25519.

`Commit.signingBytes` defines the ordered, byte-length-prefixed UTF-8 fields.
The signer role, format, public key, original branch selector, push ID, policy
and base revision are covered by the signature. The ID is `cmt_` followed by
unpadded base64url of SHA-256 over the signing bytes and binary signature.
The original selector remains immutable when another ref is created.

- `ed25519` uses a raw Ed25519 public key and signature.
- `ssh` uses the SSH wire public key and a binary OpenSSH SSHSIG envelope.
  The initial profile accepts `ssh-ed25519`, SHA-512, an empty reserved
  field and the `malt-commit` namespace. It can reuse an SSH signing key
  used with Git. A Git commit signature has a different namespace and payload.

Both formats encode the key and signature as unpadded base64url.
`nodeapi.SigningKeyID` identifies the underlying Ed25519 key across formats.
A shared key cannot distinguish physical devices. Login credentials and Bucket
ACLs govern access. The optional `X-Malt-Device-Name` header is an unsigned
display hint. Signatures do not promote a trusted Root. The advertised merge
key has no independent trust anchor unless pinned separately.

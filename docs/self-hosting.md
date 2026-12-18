# Serve a private Bucket with MALT

`malt gateway serve` runs the shared MALT node in the foreground. Each
data directory holds one Bucket, with one owner and one active process.
Clients can read proofs, store blocks, submit authenticated updates, inspect
history, create branches and push signed commits. Hosting is opt-in and
independent of the local sync daemon.

## Start the server

Create a private directory and a random owner token once. These commands
assume a Unix shell with OpenSSL and a new directory.

```sh
umask 077
mkdir -m 700 "$HOME/malt-host" && openssl rand -hex 32 > "$HOME/malt-host/owner.token"
malt gateway serve --data "$HOME/malt-host/data" --bucket bkt_docs \
  --token-file "$HOME/malt-host/owner.token" --layout flat-v1
```

The default is ordinary, unencrypted `flat-v1` UnixFS. Use `--layout rooted-v1`
for a hierarchical UnixFS Bucket. For end-to-end encrypted backups, add
`--encryption e2ee` to the server command and keep `flat-v1`. The client
encrypts data with its local backup keys. The server advertises the format
and does not hold those keys or inspect the contents of opaque blocks.

The first launch pins the Bucket ID, layout and encryption mode in the
data directory. Supply the same settings on every restart. On Windows,
restrict both the token file and data directory to the service account with
filesystem permissions. The token file must contain 32 to 4096 printable
ASCII characters without spaces, with an optional final line ending.

The default listener is `127.0.0.1:7447`. Only loopback IP addresses are
accepted by `--listen`. A local health check is available at
`http://127.0.0.1:7447/healthz`. For remote clients, keep the listener
private and place a TLS reverse proxy or authenticated tunnel in front of
it. Forward the Authorization header and keep tokens out of logs. The
daemon control socket and local filesystem are outside this API.

## Configure a client

Run `malt init` on a new client. Edit the following fields in the existing
`gateway` section of `~/.malt-client/config.json`. Keep the generated
`credential_path` and other local paths. Replace the placeholder with the
token contents and keep the config private.

```json
{
  "base_url": "http://127.0.0.1:7447",
  "bucket": "bkt_docs",
  "api_key": "<contents of owner.token>"
}
```

For a remote client use the HTTPS URL of the proxy. Restart a running client
daemon after changing its configuration. Run `malt bucket list` and check
that the returned name, layout and encryption match the server. An omitted
`encryption` field means ordinary UnixFS. The configured Bucket
already exists. This service has no web login or account creation flow.

Every holder of the token has full owner access to the Bucket. Each client
also signs its own commits with its installation key or configured SSH key.
A key identifies the signer. Access comes from the token. To revoke the
token, stop the server, replace the file with a new random value and restart.
Update authorized clients separately.

## Publication and recovery

Blocks, versioned ArcTable data and signed history use Badger under
`<data>/node.db`. An update receipt confirms storage. A signed push
publishes a commit. If a push races with another accepted update, the node
preserves the stale candidate on a conflict branch. To continue editing,
create a writable branch from that commit. This host does no automatic
merge. Client Root acceptance stays local.

Stop the server with Ctrl+C before copying the whole data directory. Keep
client encryption keys and recovery bundles separately. A copy of the node
database alone cannot decrypt encrypted backups. See [Sync watch](sync-watch.md)
and [Local archives](local-archives.md) for client-side operations.

## Replacing a store without an encryption marker

Older self-hosted stores do not record whether the files are encrypted.
The new server refuses to guess. Supplying a different flag cannot convert
or unlock that directory.

1. Pause all clients and stop the old server. Keep a complete copy of the
   data directory, the matching binaries and any external blob storage.
   Preserve the client keyring or recovery bundle separately.
2. Start the matching old server on a private copy. With the matching old
   client, export each needed branch to a **separate, private directory**.
   For an encrypted backup use the original keys and verified Root, for
   example `malt backup archive <plan> <directory> --root <CID>`. For an
   ordinary UnixFS tree the older CLI requires
   `malt backup archive --bucket <id> --branch <branch> --unixfs --root <CID> <directory>`.
   Check the resulting plaintext against the expected files. Preserve any
   unsynced working copies separately.
3. Stop the old server. Initialize the new server with a fresh data
   directory and a distinct Bucket ID. Select `--encryption e2ee` for an
   encrypted source. Check the new format with `malt bucket list` before
   binding the verified directories. For a multi-binding encrypted plan,
   bind each exported directory by name, using `--merge` for subsequent
   bindings. For ordinary UnixFS, bind the exported Root directory itself.
4. Publish to the new Bucket and test a restore to another directory before
   resuming scheduled writes. This creates new history. Keep the original
   store and keys for earlier commits, receipts and branch history.

## Embedding

`node.Open` accepts an exclusively held KV store, Bucket ID, layout, encryption and
optional immutable blob store. A caller using a separate blob store must
preserve it with the KV store. `gateway.NewHandler` supplies the same
owner-token HTTP interface. Drain all requests before closing the stores.
The caller owns their lifetime. A host providing its own policies can
compose `node.Authentication`, `node.NewCAS` and `node/httpapi` with
authorized, scoped stores without starting the standalone listener.

# Keep a local copy of a Bucket snapshot

Use `malt backup archive` to keep a separate copy of one selected version. Supply
a Root CID you obtained independently, for example from your own successful
backup. The command verifies the data against that Root and never promotes it
to an accepted Root. A CID reported by the Gateway alone does not establish
trust.

**The output contains plaintext, including files decrypted from an encrypted
backup.** Choose a private destination outside your synced folders and MALT
state. Use an encrypted local volume if the copy must be protected at rest.
The device needs read access to the remote Bucket and, for encrypted backups,
the local keys for the archived version.

## Select a snapshot

Specify the name or ID of a backup plan configured on this device. MALT
checks the Bucket's layout and encryption against the plan before reading.

```sh
malt backup archive notes /backups/notes --root "$ROOT"
```

To archive a Bucket from another device, select the Bucket by
name or ID and the branch. The branch defaults to `main`.

```sh
malt backup archive --bucket Documents --branch work --root "$ROOT" /backups/work
```

For encrypted Buckets both commands use the manifest's binding names at the selected
Root. They can retrieve an earlier version while its data remains available.
The manifest must identify the chosen Bucket and branch. The first command
also checks the plan ID.

MALT also recognizes ordinary Flat and Rooted UnixFS Buckets from their
metadata. These do not require a local backup keyring.

```sh
malt backup archive --bucket Photos --branch main --root "$ROOT" /backups/photos
```

Ordinary UnixFS trees do not contain an encrypted plan manifest identifying
a branch. The command requires the selected branch's current Head to match
the supplied Root before reading the tree. If it has moved, the command
stops. After that check every verified read uses the supplied Root, even if
the Head advances. The copy includes directories and file bytes. Ordinary
UnixFS entries use private local permissions where supported.

## Retain versions

The JSON result identifies the Bucket, branch, Root and
`plaintext_directory`. Each invocation saves one snapshot under
`<directory>/<root-cid>/`. Archiving another Root creates a separate tree.
The command does not push changes, register a sync plan or remove older
archives when files disappear remotely. It runs once. Run it for each version
you want to keep.

A repeated invocation verifies a fresh copy before comparing with an existing
tree. Matching contents reuse the original directory. If someone edited the
local copy, the command reports a conflict and leaves it untouched. Allow
enough space for a complete temporary copy even when repeating a command.
An interrupted process can leave a private `.malt-archive-*` staging directory.
Only a published Root-named directory is a completed copy.

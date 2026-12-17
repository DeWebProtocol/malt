# Sync watch

Use the local daemon to follow a directory and its encrypted Bucket branch.
A plan covers every binding on that branch. Enabling watch replaces that
plan's one-way backup schedule. Other plans keep their own settings.

For a new, empty branch, bind the source first. For a branch containing
existing data, restore its verified dataset on this device before enabling
watch. A fresh binding alone cannot authorize replacing an existing branch.
If the local baseline is missing or differs from the edit base, restore the
remote dataset to a separate directory and compare the two trees before
publishing. For a watched plan, manual `malt sync` and `malt backup` enforce
the same baseline check. An explicit conflict resolution still permits
publishing the selected result.

A cross-device restore checks the accepted Root again before installing
the files. Registration records the Root and fingerprints of that exact
installation. If you accept a newer Root between installation and
registration, the next poll still detects the new version.

```sh
malt backup bind ~/Documents --bucket documents
malt daemon start
malt backup schedule set documents --watch --every 30s
malt backup schedule list
```

The daemon reloads schedules every five seconds. The default watch interval
is 30 seconds and the minimum is five seconds. Each poll scans the contents
and metadata of the bound trees, so choose a longer interval for large
directories. The daemon needs access to the local keyring and the Gateway.

## How a poll handles changes

- With no local changes, the daemon checks the remote Head without creating
  a snapshot or pushing another commit. An unchanged, accepted Root needs no
  installation.
- With local changes, it preserves the original edit base and uses the
  encrypted backup workflow. A lost response reuses the pending push identity.
  The first publication can bootstrap an empty branch. Further edits require
  a local baseline matching the accepted base Root.
- A new remote Root must be accepted locally before it can replace files.
  This applies even after a successful push. An observation alone leaves the
  local edit base in place. When the observed Root is accepted, the daemon
  verifies and stages the dataset. It rechecks the accepted Root under the
  local trust lock before switching the working directories. If acceptance
  changed during the download, it discards the staged files and keeps the
  previous local baseline.
- An unresolved conflict stops the poll. Review the branch with
  `malt sync documents` and use `malt conflict list` for any manual checkout.
  Watch never chooses a winner or starts a plaintext merge.

Check `malt backup schedule list` for the last error and the exact Root
waiting for review. Inspect `malt root list` and confirm the CID using a
trusted source. Use the command shown in the error for that specific Root.
A locally verified candidate uses `malt root accept <alias> <cid>`.
An observed Head uses `malt root accept-observed <alias> <cid>`.
The next poll rechecks the current Head before installing changes.

Repeated failures double the retry delay from the configured interval up to
five minutes. Intervals longer than five minutes keep their original length.
The daemon persists failure history across restarts. Changing the schedule
resets the delay. To stop future polls, remove the schedule. To switch to
one-way backups, set a new schedule without `--watch`.

```sh
malt backup schedule remove documents
malt backup schedule set documents --every 6h
```

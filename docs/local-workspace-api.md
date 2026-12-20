# Local workspace API

Local applications can drive a configured workspace one operation at a time.
Start the daemon with `malt daemon start` and connect through its Unix socket
or Windows named pipe. Pass that IPC transport as `localapi.Options.HTTPClient`.
The default HTTP host is just a request label. Keep this API on the private
daemon connection.

Use a stable plan ID from the local configuration. Each request resolves that
plan again. The plan fixes the Bucket, branch, source bindings, remote and
policy. Requests cannot supply new source or destination paths, select
credentials, change policy or grant trust. The daemon calls the same plan
service as the CLI, including its workspace lease and checkout checks.

## Observe changes

This example refreshes branch indicators in an application without applying
changes to the working tree.

```go
import (
    "context"

    "github.com/dewebprotocol/malt-client/localapi"
)

func observe(ctx context.Context, ipc localapi.Doer, planID string,
    render func(localapi.FetchResult) error) error {
    client, err := localapi.New(localapi.Options{HTTPClient: ipc})
    if err != nil {
        return err
    }
    ws, err := client.Workspace(planID)
    if err != nil {
        return err
    }
    profile, err := ws.Policy(ctx)
    if err != nil {
        return err
    }
    return ws.Watch(ctx, profile.Period(), render)
}
```

`profile.Enabled` indicates whether the local daemon is running the policy
automatically. `profile.Automatic()` reports whether that profile defines
any automatic actions. Explicit application calls remain available while
daemon automation is off.

Call `Watch` only while observation is wanted. It polls serially, delivers
the initial state and reports subsequent changes including new conflict refs
even when the selected Head is unchanged. Cancellation, a failed fetch or a
callback error ends the watch. The caller decides whether and when to resume.
`Fetch` uses the daemon's persisted remote cursor, so the application receives
a complete snapshot even on a conditional hit. `Branches` returns that same
snapshot with its default branch and Bucket revision.

## Operations

The route prefix is `/v1/workspaces/{plan}/`. Escape the selector as a single
URL segment. POST requests require one JSON object of at most 1 MiB. The Go
client limits each response to 4 MiB.

| Go method | Route | Body | Effect |
| --- | --- | --- | --- |
| `Status` | GET `status` | — | Read the installed base, last observation, accepted root, pending work, local and remote conflicts, policy and changes. |
| `Diff` | GET `diff` | — | Scan for changes relative to the local index, using the plan's ignore rules. |
| `Policy` | GET `policy` | — | Read the resolved profile, including the active debounce and background automation flag. |
| `Fetch`, `Branches` | POST `fetch` | `{}` | Refresh remote tracking refs. |
| `Commit` | POST `commit` | `{"message":"Edit notes"}` | Prepare a local snapshot. |
| `Push` | POST `push` | `{}` | Publish pending work based on its original parent. |
| `Pull` | POST `pull` | `{}` | Observe the selected branch and attempt an authorized checkout. |
| `Checkout` | POST `checkout` | `{"commit_id":"…","root":"…","revision":7}` | Install only the expected branch Head, subject to local acceptance and working-tree checks. |
| `Merge` | POST `merge` | `{"expected_conflict":"…","message":"Reconcile notes"}` | Reconcile a reviewed local conflict and publish the result. |
| `Resolve` | POST `resolve` | `{"expected_conflict":"…","resolution":"manual","message":"Resolve notes"}` | Apply an explicit local resolution to the reviewed conflict. |
| `CreateBranch` | POST `branch` | `{"name":"notes","from_commit":"…"}` | Create a named branch in this Bucket at an existing commit. The selected branch stays unchanged. |

Pass `view.Head` from `ws.Fetch(ctx)` to `ws.Checkout(ctx, view.Head)` after
the user approves the exact version. Checkout compares the last fetched
Head with the supplied value. It does not make a second network observation.
The Bucket revision in `view.Refs.Revision` is a separate cursor. A new
observation does not accept a root.

For a conflict, call `ws.Status(ctx)` and inspect the returned `Conflicts`,
`Remote` and `RemoteConflicts`. Only offer a decision when the reviewed
status has a nonempty `ConflictVersion` (`conflict_version`). Keep that value
with the prompt. For example, call `ws.Merge(ctx, status.ConflictVersion, message)`
or `ws.Resolve(ctx, status.ConflictVersion, localapi.Manual, message)`.
The daemon compares the preserved candidate and the selected branch Head
under the workspace lock, including a fresh observation. Unrelated branch
updates do not invalidate the version. A missing version returns HTTP 400.
On HTTP 409, refresh the status and ask for a new decision. Never substitute
a newly fetched version into an old confirmation.

The version identifies the conflict. It does not freeze the live files.
`localapi.Manual` uses the edited merge
tree. `localapi.KeepLocal` republishes the current working tree.
`localapi.KeepRemote` replaces it with the accepted remote tree.
Both can discard changes from the other side. No resolution is selected by
default. See [Sync and watch](sync-watch.md) for the CLI workflow.

Operations return HTTP 200 on success. Policy refusals return HTTP 403,
for example when a mirror attempts to publish a branch.
A conflict, pending work or missing root approval may return HTTP 409.
A failure can include a durable publication
receipt in `result`. The Go client returns that result alongside the error.
Inspect `result.Push.Result` and `result.Push.FetchError` when present, then
refresh refs before deciding whether to retry. A `branched` receipt means
the candidate is already stored on a conflict branch.

package gateway_test

import (
	"errors"
	"testing"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/policy"
	cid "github.com/ipfs/go-cid"
)

func TestWorkspaceSignedCommitSurvivesTrustChanges(t *testing.T) {
	for _, test := range []struct{ name, encryption string }{
		{"bootstrap", ""}, {"existing", ""}, {"encrypted", "e2ee"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			var d, peer *device
			if test.name == "bootstrap" {
				d = emptyDevice(t, "flat-v1", "")
				p := d.plan
				p.Bindings = append([]backup.Binding(nil), p.Bindings...)
				p.Bindings[0].Source = t.TempDir()
				peer = &device{plan: p, dir: t.TempDir(), link: d.link}
				peer.open(t)
			} else {
				d = initialDevice(t, "flat-v1", test.encryption)
				peer = d.clone(t)
			}
			d.plan.Profile = policy.GitLike
			d.open(t)
			d.write(t, "value.txt", "local")
			local, err := d.svc.Commit(ctx, "signed before the peer published")
			requireOK(t, err)
			_, err = d.roots.AcceptCandidate(d.alias(), cid.MustParse(local.LocalRoot), "explicit")
			requireOK(t, err)
			peer.write(t, "value.txt", "remote")
			head := acceptPeerEdit(t, d, peer)
			d.open(t)
			state, err := d.roots.GetState(d.alias())
			requireOK(t, err)
			if len(state.Candidates) != 0 || len(state.Publications) != 1 || state.Accepted.Root != head.Root {
				t.Fatalf("unexpected state after two promotions: %+v", state)
			}
			result, err := d.svc.Push(ctx)
			if !errors.Is(err, backup.ErrBackupConflict) || result == nil || result.Push.Result.Status != "branched" ||
				result.Push.Result.Candidate.ID != local.LocalCommit || result.Base != local.Base {
				t.Fatalf("signed request was lost or rebased: %+v, %v", result, err)
			}
			d.open(t)
			if _, err = d.svc.Push(ctx); !errors.Is(err, backup.ErrBackupConflict) {
				t.Fatalf("cannot resume the preserved branch: %v", err)
			}
			_, err = d.svc.ResolveConflict(ctx, conflictVersion(t, d), backup.ConflictKeepRemote, "reviewed")
			requireOK(t, err)
			state, err = d.roots.GetState(d.alias())
			requireOK(t, err)
			if len(state.Publications) != 0 || state.Accepted.Root != head.Root {
				t.Fatalf("resolution retained provenance or moved trust: %+v", state)
			}
		})
	}
}

func TestWorkspaceSignedCommitRequiresExactPublication(t *testing.T) {
	d := initialDevice(t, "flat-v1", "")
	d.write(t, "value.txt", "pending")
	local, err := d.svc.Commit(t.Context(), "signed")
	requireOK(t, err)
	state, err := d.roots.GetState(d.alias())
	requireOK(t, err)
	if len(state.Publications) != 1 {
		t.Fatalf("expected only the unpublished commit: %+v", state)
	}
	for source, publication := range state.Publications {
		// A different request for the same verified content is insufficient,
		// even when the user explicitly accepts that content.
		publication.PushID += "-different"
		requireOK(t, d.roots.RecordPublication(d.alias(), source, publication))
	}
	_, err = d.roots.AcceptCandidate(d.alias(), cid.MustParse(local.LocalRoot), "explicit")
	requireOK(t, err)
	d.open(t)
	if _, err = d.svc.Push(t.Context()); !errors.Is(err, backup.ErrPendingWorkspace) {
		t.Fatalf("replayed mismatched publication: %v", err)
	}
	head, err := d.svc.Fetch(t.Context())
	requireOK(t, err)
	if head.Head != local.Base {
		t.Fatal("remote head changed during rejected publication")
	}
}

package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/bucketsync"
	"github.com/dewebprotocol/malt-client/policy"
	cid "github.com/ipfs/go-cid"
)

func watchFixture(t *testing.T) (*PlanService, *fakeSync, *recordingPlanRootPolicy, *inspectingPlanFilesystem, string) {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "docs")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(source, "value.txt")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	plan := Plan{ID: "plan-a", Name: "docs", BucketID: "bucket-a", Branch: "main", CreatedAt: now, UpdatedAt: now,
		Bindings: []Binding{{ID: "bind-a", Name: "docs", Source: source, PathName: "docs", CreatedAt: now}},
		Profile:  "sync-drive", Every: 30 * time.Second, Enabled: true}
	var order []string
	remote := &fakeSync{workspace: bucketsync.Workspace{Initialized: true}, order: &order}
	fs := newInspectingPlanFilesystem(&order)
	roots := &recordingPlanRootPolicy{}
	history, err := NewHistory(filepath.Join(dir, "history.json"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewPlanService(PlanServiceOptions{Plan: plan, LockPath: filepath.Join(dir, "plan.lock"),
		Keys: fixedKeys{epoch: 1, key: [32]byte{1}}, Sync: remote, Filesystem: fs, History: history, Roots: roots})
	if err != nil {
		t.Fatal(err)
	}
	return service, remote, roots, fs, path
}

func TestWatchPollsBothSidesAndKeepsUnacceptedChangesOutOfTheWorkingCopy(t *testing.T) {
	s, remote, roots, fs, path := watchFixture(t)
	run := func() (*Result, error) { return s.SyncWithOptions(t.Context(), "watch", SyncOptions{Watch: true}) }
	first, err := run()
	if !errors.Is(err, ErrUnacceptedRoot) || first == nil || first.CandidateRoot != fs.root.String() ||
		!slices.Contains(*fs.order, "push") || roots.accepted.Defined() {
		t.Fatalf("first publication = %#v, err=%v, operations=%v", first, err, *fs.order)
	}
	roots.accepted = fs.root
	*fs.order = nil
	if idle, err := run(); err != nil || !idle.Skipped || !slices.Equal(*fs.order, []string{"status", "observe"}) {
		t.Fatalf("idle poll = %#v, err=%v, operations=%v", idle, err, *fs.order)
	}

	base := remote.workspace.Base
	updated := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	remote.workspace.Remote = bucketsync.Head{Revision: 2, CommitID: "next", Root: updated.String()}
	remoteTree := *fs.datasets[fs.root.String()]
	remoteTree.root = updated
	fs.datasets[updated.String()] = &remoteTree
	fs.snapshots["bind-a"] = "remote"
	if _, err := run(); !errors.Is(err, ErrUnacceptedRoot) {
		t.Fatalf("unexpected acceptance: %v", err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "original" || remote.workspace.Base != base || slices.Contains(*fs.order, "push") {
		t.Fatalf("observing moved the base or touched files: %q, %v, %#v", body, err, remote.workspace)
	}
	roots.accepted = updated
	result, err := run()
	if err != nil || result.LocalRoot != updated.String() || remote.workspace.Base != remote.workspace.Remote {
		t.Fatalf("accepted refresh = %#v, %v, %#v", result, err, remote.workspace)
	}
	body, err = os.ReadFile(path)
	if err != nil || string(body) != "remote" {
		t.Fatalf("installed file = %q, %v", body, err)
	}
	*fs.order = nil
	if _, err := run(); err != nil || !slices.Equal(*fs.order, []string{"status", "observe"}) {
		t.Fatalf("unchanged installed tree was republished: %v %v", *fs.order, err)
	}
}

func TestWatchUsesOriginalBaseForDirtyFilesAndNeverResolvesConflicts(t *testing.T) {
	s, remote, roots, fs, path := watchFixture(t)
	roots.accepted = fs.root
	run := func() (*Result, error) { return s.SyncWithOptions(t.Context(), "watch", SyncOptions{Watch: true}) }
	if _, err := run(); err != nil {
		t.Fatal(err)
	}
	base := remote.workspace.Base
	remote.workspace.Remote = bucketsync.Head{Revision: 2, CommitID: "next", Root: "bafkqaaa"}
	if _, err := run(); !errors.Is(err, ErrUnacceptedRoot) {
		t.Fatalf("new observation = %v", err)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	*fs.order = nil
	result, err := run()
	if err != nil || result.Base != base || !slices.Contains(*fs.order, "push") {
		t.Fatalf("local update = %#v, %v, %v", result, err, *fs.order)
	}
	*fs.order = nil
	remote.workspace.Stashes = []bucketsync.Stash{{ID: "other", Status: "branched", Branch: "other"}}
	if _, err := run(); !errors.Is(err, ErrBackupConflict) || !slices.Equal(*fs.order, []string{"status", "observe"}) {
		t.Fatalf("branched edit was not preserved: %v, %v", err, *fs.order)
	}
	if _, err := s.SyncWithOptions(t.Context(), "", SyncOptions{Watch: true, MergeConflicts: true}); err == nil {
		t.Fatal("watch accepted implicit conflict resolution")
	}
}

func TestWatchRejectsFirstPublicationToAnExistingBranch(t *testing.T) {
	s, remote, roots, fs, _ := watchFixture(t)
	remote.workspace = bucketsyncWorkspaceInitialized(t)
	roots.accepted = fs.root
	// A first pull can populate the workspace base without establishing a
	// local snapshot. Neither a manual retry nor asking to merge is consent
	// to publish this new binding over the existing branch.
	remote.workspace.Initialized = false
	for _, opts := range []SyncOptions{{Watch: true}, {}, {MergeConflicts: true}} {
		_, err := s.SyncWithOptions(t.Context(), "", opts)
		if err == nil || !strings.Contains(err.Error(), "separate directory") {
			t.Fatalf("sync with %+v did not require a separate restore: %v", opts, err)
		}
	}
	if _, err := s.Backup(t.Context(), ""); err == nil {
		t.Fatal("manual backup bypassed the missing watch baseline")
	}
	if !slices.Contains(*fs.order, "observe") || slices.Contains(*fs.order, "pull") || slices.Contains(*fs.order, "begin:snapshot") ||
		slices.Contains(*fs.order, "push") || len(roots.candidates) != 0 {
		t.Fatalf("unexpected publication with a fresh binding: %v", *fs.order)
	}
}

func TestWatchAbandonsPreparedInstallIfAcceptedRootChangesDuringRestore(t *testing.T) {
	s, remote, roots, fs, path := watchFixture(t)
	roots.accepted = fs.root
	run := func() (*Result, error) { return s.SyncWithOptions(t.Context(), "watch", SyncOptions{Watch: true}) }
	if _, err := run(); err != nil {
		t.Fatal(err)
	}
	base := remote.workspace.Base
	updated := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	remote.workspace.Remote = bucketsync.Head{Revision: 2, CommitID: "next", Root: updated.String()}
	remoteTree := *fs.datasets[fs.root.String()]
	remoteTree.root = updated
	fs.datasets[updated.String()] = &remoteTree
	fs.snapshots["bind-a"] = "remote"
	roots.accepted = updated
	fs.onRestore = func() { roots.accepted = cid.MustParse("bafkqaaa") }
	*fs.order = nil
	if _, err := run(); !errors.Is(err, ErrUnacceptedRoot) || roots.accepted.Equals(updated) {
		t.Fatalf("trust change during restore was not detected: %v", err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "original" || remote.workspace.Base != base ||
		slices.Contains(*fs.order, "advance") || slices.Contains(*fs.order, "push") {
		t.Fatalf("stale restore affected working state: file=%q, err=%v, operations=%v", body, err, *fs.order)
	}
	last, err := s.lastBackup()
	if err != nil || last.LocalRoot != base.Root {
		t.Fatalf("baseline changed on refused install: %v, %v", last, err)
	}
	parent, err := os.ReadDir(filepath.Dir(filepath.Dir(path)))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range parent {
		if strings.HasPrefix(entry.Name(), ".malt-sync-") || strings.HasPrefix(entry.Name(), ".malt-install-pin-") {
			t.Fatalf("abandoned install left %s", entry.Name())
		}
	}
}

func restoreWatchFixture(t *testing.T) (*PlanService, *fakeSync, *recordingPlanRootPolicy, *inspectingPlanFilesystem, string) {
	t.Helper()
	source, remote, roots, fs, _ := watchFixture(t)
	roots.accepted = fs.root
	if _, err := source.Backup(t.Context(), "source"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	plan, err := NewRestorePlan(source.plan.BucketID, source.plan.Name, source.plan.Branch)
	if err != nil {
		t.Fatal(err)
	}
	history, err := NewHistory(filepath.Join(dir, "restored-history.json"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewPlanService(PlanServiceOptions{Plan: plan, LockPath: filepath.Join(dir, "restore.lock"),
		Keys: source.keys, Sync: remote, Filesystem: fs, History: history, Roots: roots})
	if err != nil {
		t.Fatal(err)
	}
	return service, remote, roots, fs, filepath.Join(dir, "restored")
}

func TestRestoreBranchRejectsChangedAcceptanceDuringDownload(t *testing.T) {
	s, _, roots, fs, destination := restoreWatchFixture(t)
	fs.onRestore = func() { roots.accepted = cid.MustParse("bafkqaaa") }
	installed, err := s.RestoreBranchTo(t.Context(), destination, false)
	if !errors.Is(err, ErrUnacceptedRoot) || installed.Root.Defined() || roots.accepted.Equals(fs.root) {
		t.Fatalf("unexpected restore result after trust change: %v, %v", installed.Root, err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale branch was installed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(destination))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".malt-restore-") || strings.HasPrefix(entry.Name(), ".malt-install-pin-") {
			t.Fatalf("abandoned restore left %s", entry.Name())
		}
	}
}

func TestWatchUsesInstalledBranchWhenTrustChangesBeforeBaseline(t *testing.T) {
	s, remote, roots, fs, destination := restoreWatchFixture(t)
	installed, err := s.RestoreBranchTo(t.Context(), destination, false)
	if err != nil {
		t.Fatal(err)
	}
	updated := cid.MustParse("bafkreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	roots.accepted = updated
	remote.workspace.Remote = bucketsync.Head{Revision: 2, CommitID: "next", Root: updated.String()}
	remoteTree := *fs.datasets[fs.root.String()]
	remoteTree.root = updated
	fs.datasets[updated.String()] = &remoteTree
	fs.snapshots["bind-a"] = "new device"
	plan := installed.Plan
	plan.Profile, plan.Every = "sync-drive", 30*time.Second
	watch, err := NewPlanService(PlanServiceOptions{Plan: plan, LockPath: filepath.Join(t.TempDir(), "plan.lock"),
		Keys: s.keys, Sync: remote, Filesystem: fs, History: s.history, Roots: roots})
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := watch.RecordRestoredBaseline(t.Context(), installed)
	if err != nil || baseline.LocalRoot != fs.root.String() {
		t.Fatalf("wrong restored baseline after trust change: %v, %v", baseline, err)
	}
	*fs.order = nil
	result, err := watch.SyncWithOptions(t.Context(), "", SyncOptions{Watch: true})
	if err != nil || result.Skipped || result.LocalRoot != updated.String() || slices.Contains(*fs.order, "push") {
		t.Fatalf("new branch was skipped or overwritten: %v, %v, %v", result, err, *fs.order)
	}
	body, err := os.ReadFile(filepath.Join(plan.Bindings[0].Source, "value.txt"))
	if err != nil || string(body) != "new device" || remote.workspace.Base != remote.workspace.Remote {
		t.Fatalf("restored watch failed to install the new branch: %q, %v", body, err)
	}
}

func TestWatchScheduleRespectsReconfigurationCancellationAndBackoff(t *testing.T) {
	s, _, _, _, _ := watchFixture(t)
	plan := s.plan
	service := &batchTestService{syncErr: errors.New("offline")}
	env := &batchTestEnvironment{plans: []Plan{plan}, services: map[string]*batchTestService{plan.ID: service}}
	runner, err := NewBatchRunner(BatchRunnerOptions{OpenEnvironment: func() (BatchEnvironment, error) { return env, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RunScheduledPlan(t.Context(), runner, s.history, plan, PlanState{}, testPolicy(t, plan), policy.Event{Timer: true}); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("watch did not surface failure: %v", err)
	}
	if !slices.Equal(service.calls, []string{"sync:"}) || service.merge[0] || !service.watch[0] {
		t.Fatalf("watch run = %#v", service)
	}
	states, err := s.history.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	state := states[plan.ID]
	if state.FailureCount != 1 || state.AttemptActive || !strings.Contains(state.LastError, "offline") {
		t.Fatalf("state = %#v", state)
	}
	for failures, want := range map[int]time.Duration{1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute, 12: 5 * time.Minute} {
		state.FailureCount = failures
		if got := NextScheduledAttempt(plan, state, testPolicy(t, plan)).Sub(state.LastAttemptAt); got != want {
			t.Fatalf("retry %d waits %s, want %s", failures, got, want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RunScheduledPlan(ctx, runner, s.history, plan, state, testPolicy(t, plan), policy.Event{Timer: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
	env.plans[0].Enabled = false
	if _, err := RunScheduledPlan(t.Context(), runner, s.history, plan, state, testPolicy(t, plan), policy.Event{Timer: true}); err == nil || len(service.calls) != 1 {
		t.Fatal("executed a stale schedule")
	}
	plan.Profile = "backup"
	plan.UpdatedAt = state.LastAttemptAt.Add(time.Second)
	env.plans[0] = plan
	if !NextScheduledAttempt(plan, state, testPolicy(t, plan)).IsZero() {
		t.Fatal("schedule change retained old delay")
	}
	if _, err := RunScheduledPlan(t.Context(), runner, s.history, plan, state, testPolicy(t, plan), policy.Event{Timer: true}); err != nil || !slices.Equal(service.calls, []string{"sync:", "backup:"}) {
		t.Fatalf("ordinary schedule = %#v, err=%v", service, err)
	}
}

func TestChangingWatchScheduleClearsPreviousFailures(t *testing.T) {
	s, _, _, _, _ := watchFixture(t)
	for i := 0; i < 8; i++ {
		if err := s.history.RecordPlanFailure(s.plan.ID, s.plan.UpdatedAt.Add(-time.Minute), errors.New("old")); err != nil {
			t.Fatal(err)
		}
	}
	states, err := s.history.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	next, err := RunScheduledPlan(t.Context(), offlineRunner{}, s.history, s.plan, states[s.plan.ID], testPolicy(t, s.plan), policy.Event{Timer: true})
	if err == nil {
		t.Fatal("expected offline failure")
	}
	states, err = s.history.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	state := states[s.plan.ID]
	if state.FailureCount != 1 || next.Sub(state.LastAttemptAt) != s.plan.Every || !NextScheduledAttempt(s.plan, state, testPolicy(t, s.plan)).Equal(next) {
		t.Fatalf("new schedule inherited old failures: %#v next %v", state, next)
	}
}

type offlineRunner struct{ PlanRunner }

func (offlineRunner) SyncPlans(context.Context, PlanRequest) (*BatchResult, error) {
	return nil, errors.New("offline")
}

func testPolicy(t *testing.T, plan Plan) policy.Profile {
	t.Helper()
	p, err := plan.ResolvePolicy(policy.Catalog{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPolicySeparatesTrackingFromPublication(t *testing.T) {
	s, _, _, _, _ := watchFixture(t)
	plan := s.plan
	plan.Profile = policy.Backup
	plan.Overrides.Fetch = "subscribe"
	profile := testPolicy(t, plan)
	service := &batchTestService{}
	env := &batchTestEnvironment{plans: []Plan{plan}, services: map[string]*batchTestService{plan.ID: service}}
	runner, err := NewBatchRunner(BatchRunnerOptions{OpenEnvironment: func() (BatchEnvironment, error) { return env, nil }})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err = s.history.RecordPlanFailure(plan.ID, now, errors.New("local failure")); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.history.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	state := snapshot[plan.ID]
	for _, e := range []policy.Event{{Remote: true}, {TrackingOnly: true, Timer: true}} {
		next, err := RunScheduledPlan(t.Context(), runner, s.history, plan, state, profile, e)
		if err != nil || !next.Equal(NextScheduledAttempt(plan, state, profile)) {
			t.Fatalf("%v %v", next, err)
		}
	}
	snapshot, err = s.history.Snapshot()
	if err != nil || snapshot[plan.ID].FailureCount != 1 || !slices.Equal(service.calls, []string{"fetch", "fetch"}) {
		t.Fatalf("tracking affected publication: %+v, %v, %v", snapshot, service.calls, err)
	}
	for _, test := range []struct {
		name string
		opts policy.Options
		want []string
	}{
		{policy.Mirror, policy.Options{}, []string{"pull"}},
		{policy.SyncDrive, policy.Options{Pull: "manual", Push: "manual"}, []string{"commit", "fetch"}},
		{policy.GitLike, policy.Options{Fetch: "poll"}, []string{"fetch"}},
	} {
		plan.Profile, plan.Overrides = test.name, test.opts
		service.calls = nil
		service.profile = testPolicy(t, plan)
		req := PlanRequest{ScheduledProfile: profile, Event: policy.Event{Timer: true}}
		if _, err := runPolicy(t.Context(), service, plan, req); err == nil || len(service.calls) != 0 {
			t.Fatal("ran a changed profile")
		}
		req.ScheduledProfile = service.profile
		if _, err := runPolicy(t.Context(), service, plan, req); err != nil || !slices.Equal(service.calls, test.want) {
			t.Fatalf("%s ran %v: %v", test.name, service.calls, err)
		}
	}
}

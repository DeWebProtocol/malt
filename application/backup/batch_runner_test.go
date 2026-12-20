package backup

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dewebprotocol/malt-client/policy"
)

type batchTestEnvironment struct {
	plans    []Plan
	services map[string]*batchTestService
	buildErr map[string]error
}

func (e *batchTestEnvironment) List() ([]Plan, error) {
	return append([]Plan(nil), e.plans...), nil
}

func (e *batchTestEnvironment) Get(selector string) (Plan, error) {
	for _, plan := range e.plans {
		if plan.ID == selector || plan.Name == selector {
			return plan, nil
		}
	}
	return Plan{}, errors.New("missing plan " + selector)
}

func (e *batchTestEnvironment) PlanService(plan Plan) (PlanOperations, error) {
	if err := e.buildErr[plan.ID]; err != nil {
		return nil, err
	}
	s := e.services[plan.ID]
	s.profile, _ = plan.ResolvePolicy(policy.Catalog{})
	return s, nil
}

type batchTestService struct {
	profile      policy.Profile
	backupResult *Result
	backupErr    error
	syncResult   *Result
	syncErr      error
	calls        []string
	merge        []bool
	expected     []string
	watch        []bool
	closes       int
	closeErr     error
}

func (s *batchTestService) Policy() policy.Profile { return s.profile }
func (s *batchTestService) Fetch(context.Context) (FetchResult, error) {
	s.calls = append(s.calls, "fetch")
	return FetchResult{}, nil
}
func (s *batchTestService) Pull(context.Context) (*Result, error) {
	s.calls = append(s.calls, "pull")
	return s.syncResult, s.syncErr
}
func (s *batchTestService) ScheduledCommit(context.Context, string) (*Result, error) {
	s.calls = append(s.calls, "commit")
	return s.backupResult, s.backupErr
}
func (s *batchTestService) Close() error {
	s.closes++
	return s.closeErr
}

func (s *batchTestService) Backup(_ context.Context, message string) (*Result, error) {
	s.calls = append(s.calls, "backup:"+message)
	return s.backupResult, s.backupErr
}

func (s *batchTestService) SyncWithOptions(_ context.Context, message string, opts SyncOptions) (*Result, error) {
	s.calls = append(s.calls, "sync:"+message)
	s.merge = append(s.merge, opts.MergeConflicts)
	s.expected = append(s.expected, opts.ExpectedConflict)
	s.watch = append(s.watch, opts.Watch)
	return s.syncResult, s.syncErr
}

func TestBatchRunnerSharesSelectionAndExecutionAcrossBackupAndSync(t *testing.T) {
	fixed := time.Date(2026, time.August, 17, 8, 9, 10, 0, time.FixedZone("test", 2*60*60))
	plans := []Plan{
		{ID: "one", Name: "documents", BucketID: "bucket-one", Branch: "main"},
		{ID: "two", Name: "photos", BucketID: "bucket-two", Branch: "archive"},
	}
	one := &batchTestService{backupResult: &Result{PlanID: "one"}, syncResult: &Result{PlanID: "one"}}
	two := &batchTestService{backupResult: &Result{PlanID: "two"}, syncResult: &Result{PlanID: "two"}}
	environment := &batchTestEnvironment{
		plans: plans,
		services: map[string]*batchTestService{
			"one": one,
			"two": two,
		},
		buildErr: map[string]error{},
	}
	opens := 0
	runner, err := NewBatchRunner(BatchRunnerOptions{
		OpenEnvironment: func() (BatchEnvironment, error) {
			opens++
			return environment, nil
		},
		Now: func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatal(err)
	}

	backup, err := runner.BackupPlans(context.Background(), PlanRequest{
		Plans: []string{"photos", "two", "documents"}, Message: "snapshot",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := planRunIDs(backup.Runs), []string{"two", "one"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("backup run order = %v, want %v", got, want)
	}
	if !backup.CompletedAt.Equal(fixed.UTC()) || backup.CompletedAt.Location() != time.UTC {
		t.Fatalf("backup completion = %v, want %v UTC", backup.CompletedAt, fixed.UTC())
	}

	syncResult, err := runner.SyncPlans(context.Background(), PlanRequest{Message: "refresh", MergeConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := planRunIDs(syncResult.Runs), []string{"one", "two"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("sync run order = %v, want %v", got, want)
	}
	if opens != 2 {
		t.Fatalf("environment opens = %d, want one coherent snapshot per operation", opens)
	}
	if got, want := one.calls, []string{"backup:snapshot", "sync:refresh"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("plan one calls = %v, want %v", got, want)
	}
	if got, want := two.calls, []string{"backup:snapshot", "sync:refresh"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("plan two calls = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(one.merge, []bool{true}) || !reflect.DeepEqual(two.merge, []bool{true}) {
		t.Fatalf("merge options were not shared across sync services: one=%v two=%v", one.merge, two.merge)
	}
	if one.closes != 2 || two.closes != 2 {
		t.Fatalf("plan service closes = one:%d two:%d, want two each", one.closes, two.closes)
	}
}

func TestBatchRunnerRequiresExactConflictConfirmationsBeforeRunningAnyPlan(t *testing.T) {
	one, two := &batchTestService{}, &batchTestService{}
	env := &batchTestEnvironment{
		plans:    []Plan{{ID: "one"}, {ID: "two"}},
		services: map[string]*batchTestService{"one": one, "two": two},
	}
	runner, err := NewBatchRunner(BatchRunnerOptions{OpenEnvironment: func() (BatchEnvironment, error) { return env, nil }})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"one", "two"}
	versions := map[string]string{"one": "X", "two": "Y"}
	for _, request := range []PlanRequest{
		{ExpectedConflicts: versions},
		{Plans: ids, ExpectedConflicts: map[string]string{"one": "X"}},
		{Plans: ids, ExpectedConflicts: map[string]string{"one": "X", "other": "Y"}},
		{Plans: ids, ExpectedConflicts: map[string]string{"one": "X", "two": ""}},
		{Plans: ids, ExpectedConflicts: versions, MergeConflicts: true},
	} {
		if _, err := runner.SyncPlans(t.Context(), request); err == nil {
			t.Fatalf("accepted invalid confirmation %+v", request)
		}
	}
	approved := PlanRequest{Plans: ids, ExpectedConflicts: versions}
	if _, err := runner.BackupPlans(t.Context(), approved); err == nil {
		t.Fatal("backup ignored conflict confirmations")
	}
	if len(one.calls)+len(two.calls) != 0 {
		t.Fatalf("ran plans before validating all confirmations: %v %v", one.calls, two.calls)
	}
	if _, err := runner.SyncPlans(t.Context(), approved); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(one.expected, []string{"X"}) || !reflect.DeepEqual(two.expected, []string{"Y"}) {
		t.Fatalf("wrong confirmation versions: %v %v", one.expected, two.expected)
	}
}

func TestBatchResultApplyRetryPreservesOtherPlansAndPartialReceipts(t *testing.T) {
	result := BatchResult{
		Operation: "sync",
		Runs:      []PlanRun{{PlanID: "mirror"}, {PlanID: "docs"}},
		Failures:  []PlanFailure{{PlanID: "docs", Conflict: true}, {PlanID: "offline", Error: "unreachable"}},
	}
	err := result.ApplyRetry(&BatchResult{Runs: []PlanRun{{PlanID: "docs"}}})
	var batchErr *BatchError
	if !errors.As(err, &batchErr) || len(batchErr.Failures) != 1 || batchErr.Failures[0].PlanID != "offline" {
		t.Fatalf("successful merge hid an unrelated error: %+v %v", result, err)
	}
	if got := planRunIDs(result.Runs); !reflect.DeepEqual(got, []string{"mirror", "docs", "docs"}) {
		t.Fatalf("lost earlier receipts: %v", got)
	}
	if err := result.ApplyRetry(&BatchResult{Failures: []PlanFailure{{PlanID: "offline", Error: "canceled"}}}); err == nil ||
		len(result.Failures) != 1 || result.Failures[0].Error != "canceled" {
		t.Fatalf("retry did not replace the earlier failure: %+v %v", result, err)
	}
	if err := result.ApplyRetry(&BatchResult{Runs: []PlanRun{{PlanID: "offline"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestBatchRunnerReportsPlanServiceCloseFailure(t *testing.T) {
	plan := Plan{ID: "one", Name: "documents", BucketID: "bucket-one", Branch: "main"}
	closeFailure := errors.New("release transport")
	service := &batchTestService{backupResult: &Result{PlanID: plan.ID}, closeErr: closeFailure}
	environment := &batchTestEnvironment{
		plans: []Plan{plan}, services: map[string]*batchTestService{plan.ID: service}, buildErr: map[string]error{},
	}
	runner, err := NewBatchRunner(BatchRunnerOptions{OpenEnvironment: func() (BatchEnvironment, error) { return environment, nil }})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.BackupPlans(t.Context(), PlanRequest{})
	if !errors.Is(err, closeFailure) || result == nil || len(result.Failures) != 1 || service.closes != 1 {
		t.Fatalf("close failure result=%#v err=%v closes=%d", result, err, service.closes)
	}
}

func TestBatchRunnerReturnsPartialRunsAndTypedFailures(t *testing.T) {
	plan := Plan{ID: "one", Name: "documents", BucketID: "bucket-one", Branch: "main"}
	conflict := &ConflictError{Plan: plan.ID, Branch: "conflicts/local", ConflictVersion: "X"}
	service := &batchTestService{backupResult: &Result{PlanID: plan.ID}, backupErr: conflict}
	environment := &batchTestEnvironment{
		plans: []Plan{plan}, services: map[string]*batchTestService{plan.ID: service}, buildErr: map[string]error{},
	}
	runner, err := NewBatchRunner(BatchRunnerOptions{
		OpenEnvironment: func() (BatchEnvironment, error) { return environment, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.BackupPlans(context.Background(), PlanRequest{})
	if err == nil || !errors.Is(err, ErrBackupConflict) {
		t.Fatalf("backup error = %v, want wrapped conflict", err)
	}
	var batchErr *BatchError
	if !errors.As(err, &batchErr) || len(batchErr.Failures) != 1 {
		t.Fatalf("batch error = %#v, want one typed failure", err)
	}
	if len(result.Runs) != 1 || len(result.Failures) != 1 {
		t.Fatalf("partial result = %#v, want one run and one failure", result)
	}
	failure := result.Failures[0]
	if !failure.Conflict || !failure.MergeAvailable || failure.ConflictBranch != "conflicts/local" || failure.ConflictVersion != "X" {
		t.Fatalf("conflict metadata = %#v", failure)
	}
}

func TestBatchRunnerRejectsInvalidOrUnavailableEnvironments(t *testing.T) {
	if _, err := NewBatchRunner(BatchRunnerOptions{}); err == nil {
		t.Fatal("NewBatchRunner accepted a nil environment factory")
	}

	tests := []struct {
		name string
		open func() (BatchEnvironment, error)
		want string
	}{
		{
			name: "open failure",
			open: func() (BatchEnvironment, error) { return nil, errors.New("load runtime config") },
			want: "load runtime config",
		},
		{
			name: "nil environment",
			open: func() (BatchEnvironment, error) { return nil, nil },
			want: "environment is nil",
		},
		{
			name: "no plans",
			open: func() (BatchEnvironment, error) {
				return &batchTestEnvironment{services: map[string]*batchTestService{}, buildErr: map[string]error{}}, nil
			},
			want: "no backup plans are configured",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner, err := NewBatchRunner(BatchRunnerOptions{OpenEnvironment: test.open})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := runner.BackupPlans(context.Background(), PlanRequest{}); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("BackupPlans error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestBatchRunnerRecordsCancellationWithoutConstructingPlanService(t *testing.T) {
	plan := Plan{ID: "one", Name: "documents", BucketID: "bucket-one", Branch: "main"}
	environment := &batchTestEnvironment{
		plans: []Plan{plan}, services: map[string]*batchTestService{}, buildErr: map[string]error{},
	}
	runner, err := NewBatchRunner(BatchRunnerOptions{
		OpenEnvironment: func() (BatchEnvironment, error) { return environment, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := runner.SyncPlans(ctx, PlanRequest{})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("sync error = %v, want context cancellation", err)
	}
	if len(result.Runs) != 0 || len(result.Failures) != 1 || result.Failures[0].Error != context.Canceled.Error() {
		t.Fatalf("canceled result = %#v", result)
	}
}

func planRunIDs(runs []PlanRun) []string {
	result := make([]string, len(runs))
	for index, run := range runs {
		result[index] = run.PlanID
	}
	return result
}

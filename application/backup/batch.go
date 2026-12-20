package backup

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/dewebprotocol/malt-client/policy"
)

type PlanRequest struct {
	// Only in-process scheduler calls carry a plan revision. The batch
	// runner rechecks it after acquiring its lock and reloading the catalog.
	Event             policy.Event   `json:"-"`
	ScheduledProfile  policy.Profile `json:"-"`
	ScheduledRevision time.Time      `json:"-"`
	Plans             []string       `json:"plans,omitempty"`
	Message           string         `json:"message,omitempty"`
	MergeConflicts    bool           `json:"merge_conflicts,omitempty"`
	// Interactive retries target the exact conflicts approved by the user.
	// MergeConflicts is the separate, explicit --merge policy.
	ExpectedConflicts map[string]string `json:"expected_conflicts,omitempty"`
}

type PlanRun struct {
	PlanID   string  `json:"plan_id"`
	PlanName string  `json:"plan_name"`
	BucketID string  `json:"bucket_id"`
	Branch   string  `json:"branch"`
	Result   *Result `json:"result,omitempty"`
}

type PlanFailure struct {
	PlanID            string            `json:"plan_id"`
	PlanName          string            `json:"plan_name"`
	BucketID          string            `json:"bucket_id"`
	Branch            string            `json:"branch"`
	Conflict          bool              `json:"conflict,omitempty"`
	ConflictBranch    string            `json:"conflict_branch,omitempty"`
	ConflictVersion   string            `json:"conflict_version,omitempty"`
	MergeAvailable    bool              `json:"merge_available,omitempty"`
	Checkout          *ConflictCheckout `json:"checkout,omitempty"`
	TrustAlias        string            `json:"trust_alias,omitempty"`
	ObservedRoot      string            `json:"observed_root,omitempty"`
	AcceptedRoot      string            `json:"accepted_root,omitempty"`
	CandidateRecorded bool              `json:"candidate_recorded,omitempty"`
	Error             string            `json:"error"`
}

type BatchResult struct {
	Operation   string        `json:"operation"`
	Runs        []PlanRun     `json:"runs"`
	Failures    []PlanFailure `json:"failures,omitempty"`
	CompletedAt time.Time     `json:"completed_at"`
}

// ApplyRetry retains all run receipts, including a publication that needed
// root approval. Only plans that actually ran or failed replace prior failures.
// A canceled retry can leave part of the selected batch untouched.
func (r *BatchResult) ApplyRetry(next *BatchResult) error {
	touched := make(map[string]bool, len(next.Runs)+len(next.Failures))
	for _, run := range next.Runs {
		touched[run.PlanID] = true
	}
	for _, failure := range next.Failures {
		touched[failure.PlanID] = true
	}
	remaining := r.Failures[:0]
	for _, failure := range r.Failures {
		if !touched[failure.PlanID] {
			remaining = append(remaining, failure)
		}
	}
	r.Runs = append(r.Runs, next.Runs...)
	r.Failures = append(remaining, next.Failures...)
	r.CompletedAt = next.CompletedAt
	return NewBatchError(r.Operation, r.Failures, nil)
}

type PlanRunner interface {
	BackupPlans(context.Context, PlanRequest) (*BatchResult, error)
	SyncPlans(context.Context, PlanRequest) (*BatchResult, error)
}

type BatchError struct {
	Operation string
	Failures  []PlanFailure
	causes    []error
}

func NewBatchError(operation string, failures []PlanFailure, causes []error) error {
	if len(failures) == 0 {
		return nil
	}
	return &BatchError{
		Operation: strings.TrimSpace(operation),
		Failures:  append([]PlanFailure(nil), failures...),
		causes:    append([]error(nil), causes...),
	}
}

func (e *BatchError) Error() string {
	if e == nil {
		return ""
	}
	conflicts := 0
	for _, failure := range e.Failures {
		if failure.Conflict {
			conflicts++
		}
	}
	if conflicts == len(e.Failures) {
		return fmt.Sprintf("%s completed with %d backup conflict(s)", e.Operation, conflicts)
	}
	if conflicts != 0 {
		return fmt.Sprintf("%s completed with %d failure(s), including %d backup conflict(s)", e.Operation, len(e.Failures), conflicts)
	}
	return fmt.Sprintf("%s completed with %d failure(s)", e.Operation, len(e.Failures))
}

func (e *BatchError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return append([]error(nil), e.causes...)
}

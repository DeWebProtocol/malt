package backup

import (
	"context"
	"fmt"
	"time"

	"github.com/dewebprotocol/malt-client/policy"
	cid "github.com/ipfs/go-cid"
)

// ResolvePolicy is shared by the scheduler, foreground runs and local API.
// An unscheduled workspace can still be driven explicitly by an application.
func (p Plan) ResolvePolicy(c policy.Catalog) (policy.Profile, error) {
	name := p.Profile
	if name == "" {
		name = policy.SyncDrive
		if p.Every > 0 {
			name = policy.Backup
		}
	}
	profile, err := c.Resolve(name, p.Overrides)
	if err != nil {
		return policy.Profile{}, err
	}
	if p.Every > 0 {
		profile.Interval = p.Every.String()
	}
	profile.Enabled = p.Scheduled() && profile.Automatic()
	return profile, nil
}

func (s *PlanService) PlanName() string { return s.plan.Name }

func (s *PlanService) Policy() policy.Profile { return s.policy }

func (s *PlanService) allowPublish() error {
	if !s.policy.CanPublish() {
		return fmt.Errorf("%w: workspace profile %q is read-only", policy.ErrForbidden, s.policy.Name)
	}
	return nil
}

// SetPolicy updates the workspace and its trigger in one plan-store transaction.
// No settings, schedules or device paths enter the shared Bucket.
func (s *PlanStore) SetPolicy(selector string, catalog policy.Catalog, name string, overrides policy.Options, enable bool) (Plan, error) {
	if err := overrides.Validate(); err != nil {
		return Plan{}, err
	}
	if name == "" {
		return Plan{}, fmt.Errorf("a workspace profile is required")
	}
	return s.configure(selector, catalog, func(p *Plan) {
		p.Every, _ = time.ParseDuration(overrides.Interval)
		overrides.Interval = ""
		p.Profile, p.Overrides, p.Enabled = name, overrides, enable
	})
}

// Only an explicit interval is stored. Inherited intervals follow catalog edits.
func (s *PlanStore) configure(selector string, catalog policy.Catalog, change func(*Plan)) (Plan, error) {
	var result Plan
	err := s.withFile(true, func(value *planFile) error {
		id, plan, err := selectPlan(value.Plans, selector)
		if err != nil {
			return err
		}
		change(&plan)
		profile, err := plan.ResolvePolicy(catalog)
		if err != nil {
			return err
		}
		if plan.Enabled && !profile.Automatic() {
			return fmt.Errorf("profile %q has no automatic operation", profile.Name)
		}
		plan.UpdatedAt = time.Now().UTC()
		value.Plans[id] = plan
		result = clonePlan(plan)
		return nil
	})
	return result, err
}

func (p Plan) Scheduled() bool {
	return p.Enabled && (p.Profile != "" || p.Every > 0)
}

// Merge is an explicit request to reconcile a preserved candidate. It must
// never stage unrelated edits if the conflict was resolved in another process.
func (s *PlanService) Merge(ctx context.Context, message string) (*Result, error) {
	if err := s.allowPublish(); err != nil {
		return nil, err
	}
	if err := s.allowPull(); err != nil {
		return nil, err
	}
	unlock, err := s.lockWorkspace()
	if err != nil {
		return nil, err
	}
	defer unlock()
	local, err := s.sync.Status()
	if err != nil {
		return nil, err
	}
	if len(local.Stashes) != 1 || firstBranchedStash(local) == nil {
		return nil, fmt.Errorf("merge requires exactly one preserved local conflict")
	}
	root, err := s.acceptedObservedRoot(ctx, cid.Undef)
	if err != nil {
		return nil, err
	}
	if err := s.mergeBranchedCandidate(ctx, root); err != nil {
		return nil, err
	}
	return s.syncLocked(ctx, message, syncBackup)
}

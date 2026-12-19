package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/internal/bucketbranch"
	"github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/nodeapi"
	"github.com/dewebprotocol/malt-client/policy"
	"github.com/dewebprotocol/malt-client/transport"
)

// Workspace uses a single configuration snapshot for both the plan service
// and explicit ref creation. The caller owns Close after a successful open.
type Workspace struct {
	*backup.PlanService
	services *Services
	cfg      *config.Config
	plan     backup.Plan
}

func (s *Services) OpenWorkspace(selector string) (*Workspace, error) {
	cfg, err := s.Config()
	if err != nil {
		return nil, err
	}
	store, err := s.PlanStore(cfg)
	if err != nil {
		return nil, err
	}
	plan, err := store.Get(selector)
	if err != nil {
		return nil, err
	}
	service, err := s.PlanService(cfg, plan)
	if err != nil {
		return nil, err
	}
	return &Workspace{PlanService: service, services: s, cfg: cfg, plan: plan}, nil
}

// An operation may have waited behind an interactive edit. Discard a stale
// decision instead of applying the previous profile to a new plan revision.
func (s *Services) checkWorkspacePolicy(cfg *config.Config, plan backup.Plan, expected policy.Profile) error {
	current, err := s.Config()
	if err != nil {
		return err
	}
	if current.Backup.PlansPath != cfg.Backup.PlansPath {
		return fmt.Errorf("%w: workspace location changed", policy.ErrForbidden)
	}
	store, err := s.PlanStore(current)
	if err != nil {
		return err
	}
	latest, err := store.Get(plan.ID)
	if err != nil {
		return err
	}
	actual, err := latest.ResolvePolicy(current.Workspace.PolicyCatalog())
	if err != nil {
		return err
	}
	if !latest.UpdatedAt.Equal(plan.UpdatedAt) || actual != expected {
		return fmt.Errorf("%w: workspace configuration changed, reopen %s", policy.ErrForbidden, plan.Name)
	}
	return nil
}

// CreateBranch is an explicit publication of a pointer to a known commit.
// It never checks out the new branch or moves this workspace's edit base.
func (w *Workspace) CreateBranch(ctx context.Context, name, commit string) (nodeapi.ObservedHead, error) {
	if !w.Policy().CanPublish() {
		return nodeapi.ObservedHead{}, fmt.Errorf("%w: profile %q does not allow branch creation", policy.ErrForbidden, w.Policy().Name)
	}
	if commit == "" || strings.TrimSpace(commit) != commit {
		return nodeapi.ObservedHead{}, fmt.Errorf("branch creation requires an exact commit ID")
	}
	branch, err := bucketbranch.NormalizeExplicit(name)
	if err != nil {
		return nodeapi.ObservedHead{}, err
	}
	if err := w.services.checkWorkspacePolicy(w.cfg, w.plan, w.Policy()); err != nil {
		return nodeapi.ObservedHead{}, err
	}
	opts, err := RequiredGatewayOptions(w.cfg, w.plan.BucketID, w.plan.Branch)
	if err != nil {
		return nodeapi.ObservedHead{}, err
	}
	remote, err := transport.New(opts)
	if err != nil {
		return nodeapi.ObservedHead{}, err
	}
	ref, err := remote.CreateBucketBranch(ctx, branch, commit)
	if err != nil {
		return nodeapi.ObservedHead{}, err
	}
	if err := transport.ValidateBucketHeadForBranch(w.plan.BucketID, branch, *ref); err != nil {
		return nodeapi.ObservedHead{}, err
	}
	if ref.CommitID != commit {
		return nodeapi.ObservedHead{}, fmt.Errorf("created branch does not point to the requested commit")
	}
	return nodeapi.ObservedHead{
		DatasetID: ref.BucketID, Name: ref.Name, Kind: ref.Kind, State: ref.State,
		CommitID: ref.CommitID, Root: ref.Root, Revision: ref.Revision,
		CreatedBy: ref.CreatedBy, CreatedAt: ref.CreatedAt, UpdatedAt: ref.UpdatedAt,
	}, nil
}

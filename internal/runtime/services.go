// Package runtime composes the MALT local runtime's reusable application
// services. Process adapters such as Cobra commands and the daemon control
// plane use this package instead of rebuilding transport, trust, keyring, and
// UnixFS dependencies themselves.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/dewebprotocol/malt-client/application"
	clientbackup "github.com/dewebprotocol/malt-client/application/backup"
	"github.com/dewebprotocol/malt-client/bucketsync"
	clientconfig "github.com/dewebprotocol/malt-client/internal/config"
	"github.com/dewebprotocol/malt-client/internal/keyring"
	"github.com/dewebprotocol/malt-client/policy"
	gatewayclient "github.com/dewebprotocol/malt-client/transport"
	truststore "github.com/dewebprotocol/malt-client/trust"
	"github.com/dewebprotocol/malt-client/unixfs"
)

// Services is the process-independent composition root for local runtime
// application services. It retains only the configuration path; each operation
// loads one coherent configuration snapshot so a long-running daemon observes
// safely written configuration updates.
type Services struct {
	configPath string
	plans      *clientbackup.BatchRunner
}

func NewServices(configPath string) (*Services, error) {
	if strings.TrimSpace(configPath) == "" {
		var err error
		configPath, err = clientconfig.DefaultPath()
		if err != nil {
			return nil, err
		}
	}
	services := &Services{configPath: filepath.Clean(configPath)}
	runner, err := clientbackup.NewBatchRunner(clientbackup.BatchRunnerOptions{
		OpenEnvironment: services.openPlanEnvironment,
	})
	if err != nil {
		return nil, err
	}
	services.plans = runner
	return services, nil
}

func (s *Services) Config() (*clientconfig.Config, error) {
	if s == nil {
		return nil, fmt.Errorf("runtime services are nil")
	}
	return clientconfig.Load(s.configPath)
}

func (s *Services) ConfigPath() string {
	if s == nil {
		return ""
	}
	return s.configPath
}

func (s *Services) BackupPlans(ctx context.Context, request clientbackup.PlanRequest) (*clientbackup.BatchResult, error) {
	if s == nil || s.plans == nil {
		return nil, fmt.Errorf("runtime plan service is not configured")
	}
	return s.plans.BackupPlans(ctx, request)
}

func (s *Services) SyncPlans(ctx context.Context, request clientbackup.PlanRequest) (*clientbackup.BatchResult, error) {
	if s == nil || s.plans == nil {
		return nil, fmt.Errorf("runtime plan service is not configured")
	}
	return s.plans.SyncPlans(ctx, request)
}

func (s *Services) PlanStore(cfg *clientconfig.Config) (*clientbackup.PlanStore, error) {
	if s == nil {
		return nil, fmt.Errorf("runtime services are nil")
	}
	if cfg == nil {
		var err error
		cfg, err = s.Config()
		if err != nil {
			return nil, err
		}
	}
	return clientbackup.OpenPlanStore(cfg.Backup.PlansPath)
}

// PinEmptyWorkspace fetches the complete ref set when opening a new workspace. It
// cannot reset a known non-empty reference or replace unpublished work.
func PinEmptyWorkspace(ctx context.Context, cfg *clientconfig.Config, remote *gatewayclient.Client) error {
	if cfg == nil || remote == nil {
		return fmt.Errorf("workspace requires a configured Bucket")
	}
	refs, err := bucketsync.OpenRemoteBranch(cfg.Workspace.StatePath, remote, remote.SelectedBucket(), remote.SelectedBucketBranch())
	if err != nil {
		return err
	}
	current, err := refs.Observe(ctx)
	if err != nil {
		return err
	}
	if current.Remote != (bucketsync.Head{}) {
		return fmt.Errorf("Bucket branch %q already has data; no plan was bound. First run `malt restore --bucket %s --branch %s <directory>` in a separate directory", current.Branch, current.BucketID, current.Branch)
	}
	return refs.AdvanceBase(bucketsync.Head{}, bucketsync.Head{})
}

func (s *Services) PlanService(cfg *clientconfig.Config, plan clientbackup.Plan) (service *clientbackup.PlanService, resultErr error) {
	if s == nil {
		return nil, fmt.Errorf("runtime services are nil")
	}
	if cfg == nil {
		var err error
		cfg, err = s.Config()
		if err != nil {
			return nil, err
		}
	}
	if err := ValidateGlobalIgnorePath(s.configPath, cfg); err != nil {
		return nil, err
	}
	remoteOptions, err := RequiredGatewayOptions(cfg, plan.BucketID, plan.Branch)
	if err != nil {
		return nil, err
	}
	format := gatewayclient.BucketFormat{Layout: gatewayclient.BucketLayout(plan.Layout), Encryption: gatewayclient.BucketEncryption(plan.Encryption)}
	if format.Layout == "" {
		// An unpinned plan has never authorized uploading plaintext.
		format.Layout = gatewayclient.BucketLayoutFlatV1
		format.Encryption = gatewayclient.BucketEncryptionE2EE
	}
	remoteOptions.ExpectedBucketFormat = &format
	remote, err := gatewayclient.New(remoteOptions)
	if err != nil {
		return nil, err
	}
	blocks, err := ComposeCAS(cfg, remote, true)
	if err != nil {
		return nil, err
	}
	transferredBlocks := false
	defer func() {
		if !transferredBlocks {
			resultErr = errors.Join(resultErr, blocks.Close())
		}
	}()
	var keys clientbackup.KeySource
	var filesystem clientbackup.PlanFilesystem
	if plan.Plain() {
		filesystem, err = clientbackup.NewPlainPlanFilesystem(plan, unixfs.LayoutKind(plan.Layout), remote, remote, blocks, remote)
	} else {
		keys, err = keyring.Open(cfg.Backup.KeyringPath)
		if err != nil {
			return nil, err
		}
		filesystem, err = clientbackup.NewPlanFilesystem(remote, remote, blocks, remote)
	}
	if err != nil {
		return nil, err
	}
	syncer, err := bucketsync.OpenRemoteBranch(cfg.Workspace.StatePath, remote, plan.BucketID, plan.Branch)
	if err != nil {
		return nil, err
	}
	statePath := PlanHistoryPath(cfg, plan.ID)
	history, err := clientbackup.NewHistory(statePath)
	if err != nil {
		return nil, err
	}
	trustStore, err := truststore.Open(cfg.Daemon.StatePath)
	if err != nil {
		return nil, fmt.Errorf("open trust store: %w", err)
	}
	roots, err := application.NewRoots(trustStore)
	if err != nil {
		return nil, err
	}
	operationLock := planOperationLock(cfg, plan.ID)
	planStore, err := s.PlanStore(cfg)
	if err != nil {
		return nil, err
	}
	allPlans, err := planStore.List()
	if err != nil {
		return nil, err
	}
	var checkPolicy func(policy.Profile) error
	var restoreProtected []string
	for _, existingPlan := range allPlans {
		// A restore preview may have no saved plan. Only bound workspaces
		// can have queued work from a previous configuration.
		if plan.ID == existingPlan.ID {
			checkPolicy = func(profile policy.Profile) error {
				return s.checkWorkspacePolicy(cfg, plan, profile)
			}
		}
		for _, binding := range existingPlan.Bindings {
			restoreProtected = append(restoreProtected, binding.Source)
		}
	}
	protected := append(
		s.ProtectedPaths(cfg),
		statePath, statePath+".lock", operationLock,
		operationLock+".sync-transaction.json", operationLock+".restore-transaction.json",
		operationLock+".sync-transaction.json.installed",
		operationLock+".conflicts", operationLock+".encrypted-snapshots",
		operationLock+".index", operationLock+".outbox", PlanIgnorePath(cfg, plan.ID),
	)
	service, resultErr = clientbackup.NewPlanServiceWithRelease(clientbackup.PlanServiceOptions{
		Plan: plan, LockPath: operationLock, Keys: keys, Sync: syncer,
		CheckPolicy: checkPolicy, Policies: cfg.Workspace.PolicyCatalog(), Ignore: &cfg.Workspace.Ignore, Watch: cfg.Workspace.Watch,
		Filesystem: filesystem, History: history, Roots: roots,
		Protected: protected, RestoreProtected: restoreProtected,
	}, blocks.Close)
	if resultErr == nil {
		transferredBlocks = true
	}
	return service, resultErr
}

func (s *Services) ProtectedPaths(cfg *clientconfig.Config) []string {
	if s == nil || cfg == nil {
		return nil
	}
	return ProtectedPaths(s.configPath, cfg)
}

func ProtectedPaths(configPath string, cfg *clientconfig.Config) []string {
	if cfg == nil {
		return nil
	}
	paths := []string{
		filepath.Clean(configPath),
		cfg.Gateway.CredentialPath,
		cfg.Gateway.CredentialPath + ".commit-key",
		cfg.Backup.KeyringPath,
		cfg.Backup.PlansPath,
		cfg.Backup.HistoryDir,
		cfg.Workspace.StatePath,
		cfg.Workspace.Ignore.GlobalFile,
		cfg.Daemon.StatePath,
		cfg.Daemon.SocketPath,
		cfg.Daemon.SocketPath + ".pid",
		cfg.Filesystem.MountsPath,
		cfg.Filesystem.MountsPath + ".lock",
		cfg.Filesystem.MountsPath + ".manager.lock",
		cfg.Filesystem.CacheDir,
		cfg.Filesystem.WritableStateDir,
		cfg.Transport.LocalCASDir,
	}
	if path := cfg.Gateway.SSHSigningKey; path != "" {
		paths = append(paths, path)
		// An agent selector is often stored next to its private key.
		if private, ok := strings.CutSuffix(path, ".pub"); ok && filepath.Base(path) != ".pub" {
			paths = append(paths, private)
		}
	}
	return paths
}

// ValidateGlobalIgnorePath keeps an accidental alias to config, credentials
// or runtime state out of both the rule reader and the global reset command.
func ValidateGlobalIgnorePath(configPath string, cfg *clientconfig.Config) error {
	if cfg == nil || cfg.Workspace.Ignore.GlobalFile == "" {
		return fmt.Errorf("global ignore path is required")
	}
	protected := *cfg
	protected.Workspace.Ignore.GlobalFile = ""
	if err := clientbackup.ValidateSource(cfg.Workspace.Ignore.GlobalFile, ProtectedPaths(configPath, &protected)); err != nil {
		return fmt.Errorf("invalid global ignore path: %w", err)
	}
	return nil
}

func planOperationLock(cfg *clientconfig.Config, planID string) string {
	return PlanHistoryPath(cfg, planID) + ".operation.lock"
}

// PlanIgnorePath locates an override file outside the bound directories.
func PlanIgnorePath(cfg *clientconfig.Config, planID string) string {
	return planOperationLock(cfg, planID) + ".ignore"
}

func PlanHistoryPath(cfg *clientconfig.Config, planID string) string {
	if cfg == nil {
		return ""
	}
	return filepath.Join(cfg.Backup.HistoryDir, planID+".json")
}

type planEnvironment struct {
	services *Services
	config   *clientconfig.Config
	store    *clientbackup.PlanStore
}

func (s *Services) openPlanEnvironment() (clientbackup.BatchEnvironment, error) {
	cfg, err := s.Config()
	if err != nil {
		return nil, err
	}
	store, err := s.PlanStore(cfg)
	if err != nil {
		return nil, err
	}
	return &planEnvironment{services: s, config: cfg, store: store}, nil
}

func (e *planEnvironment) List() ([]clientbackup.Plan, error) {
	return e.store.List()
}

func (e *planEnvironment) Get(selector string) (clientbackup.Plan, error) {
	return e.store.Get(selector)
}

func (e *planEnvironment) PlanService(plan clientbackup.Plan) (clientbackup.PlanOperations, error) {
	return e.services.PlanService(e.config, plan)
}

var _ clientbackup.PlanRunner = (*Services)(nil)
var _ clientbackup.BatchEnvironment = (*planEnvironment)(nil)

package observability

// Gateway-owned materialization cache phases refine Gateway's enclosing
// materialization phase. They are diagnostics only and are intentionally not
// part of any protocol or proof format.
const (
	PhaseMaterializationCacheMemoryHit Phase = "materialization-cache-memory-hit"
	PhaseMaterializationCacheDiskHit   Phase = "materialization-cache-disk-hit"
	PhaseMaterializationCacheValidate  Phase = "materialization-cache-validate"
	PhaseMaterializationSourceRead     Phase = "materialization-source-read"
)

const (
	PhaseAuthenticationRecovery  Phase = "authentication-recover-state"
	PhaseAuthenticationRebuild   Phase = "authentication-rebuild-nodes"
	PhaseAuthenticationRootCheck Phase = "authentication-root-check"
	PhaseAuthenticationNodeHit   Phase = "authentication-node-cache-hit"
)

const (
	PhaseAuthenticationPreparation    Phase = "authentication-prepare"
	PhaseAuthenticationPreparationHit Phase = "authentication-preparation-cache-hit"
	PhaseAuthenticationQueryHit       Phase = "authentication-query-cache-hit"
)

// PhaseAuthenticationProof measures elapsed time for all selected proof jobs.
// Individual backend opening spans overlap when Roots are proved concurrently.
const PhaseAuthenticationProof Phase = "authentication-proof"

// PhaseArcTableLookup observes actual ArcTable calls below the typed node cache.
// It is nested inside Gateway node loading, not an additional disjoint cost.
const PhaseArcTableLookup Phase = "gateway-arctable-lookup"

// PhaseRelationLookup observes original-label query selection, outside Core
// authentication materialization. It must not inflate the nested v3 ArcTable
// measurement used by existing evaluation records.
const PhaseRelationLookup Phase = "gateway-relation-lookup"

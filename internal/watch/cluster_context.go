// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/kubeconfig"
	"github.com/ConfigButler/gitops-reverser/internal/types"
	"github.com/ConfigButler/gitops-reverser/internal/typeset"
)

// configPlaneClusterID identifies the CONFIG PLANE context — the cluster the operator itself runs
// in, where its own CRs live. It owns the operator's own duties (the CRD/APIService trigger
// informers, the singleton catalog metrics, the injected test clients) and is always present.
//
// It is deliberately the empty string, which no source-cluster id can ever be (an id is a
// KubeProvider's namespace/name), so the config plane can never collide with — or be mistaken for —
// a source cluster. NO PROVIDER NAME IS SPECIAL: what makes a source cluster in-cluster is the
// provider's spec.inCluster, resolved per provider and consented to by the installation.
const configPlaneClusterID = ""

// inClusterConfigVersion prefixes the version token the resolver returns for an inCluster provider.
// There is no Secret to rotate, so only the provider's UID follows it.
const inClusterConfigVersion = "in-cluster"

// SourceClusterResolver turns a source cluster (a KubeProvider's namespace and name) into a
// rest.Config by reading the KubeProvider and the kubeconfig Secret it names from its own
// namespace. It is an interface so the watch manager grows no Kubernetes client of its own for
// this, and so tests can stand up a remote cluster without a Secret. The concrete implementation
// lives in source_cluster_resolver.go.
type SourceClusterResolver interface {
	// ResolveSourceCluster returns the rest.Config for a KubeProvider, and an opaque version token
	// that changes when the resolved config changes (the provider's UID, the Secret, key and
	// resourceVersion it reads, and the client throttle), and only then: a change restarts every
	// watch on the cluster. An unknown or unreadable provider is an error:
	// mirroring the wrong cluster into a folder is worse than mirroring none.
	//
	// A NIL config with a nil error means the provider sets spec.inCluster and the installation
	// allows it: the operator's OWN cluster. This is the ONLY authority on whether a source cluster
	// is in-cluster; nothing keys that off the provider's name, and a provider the installation does
	// not allow is an error here, never the operator's identity.
	ResolveSourceCluster(
		ctx context.Context, provider k8stypes.NamespacedName,
	) (cfg *rest.Config, version string, err error)
}

// SourceClusterID is the id the watch data plane keys a source cluster's context on: the
// KubeProvider's namespace/name. Two providers with one name in two namespaces are two clusters.
func SourceClusterID(provider k8stypes.NamespacedName) string { return provider.String() }

// sourceClusterKey is the KubeProvider a source-cluster id names. Neither a namespace nor a name
// can contain "/", so the id splits exactly once.
func sourceClusterKey(clusterID string) k8stypes.NamespacedName {
	namespace, name, _ := strings.Cut(clusterID, "/")
	return k8stypes.NamespacedName{Namespace: namespace, Name: name}
}

// clusterContext holds everything that used to be a Manager-wide singleton and is in fact a
// property of ONE cluster: its API surface catalog, the followability registry derived from
// it, and the clients that reach it.
//
// There are two kinds. The CONFIG PLANE context (configPlaneClusterID) is the operator's own
// cluster: it owns the API-surface trigger informers, the singleton catalog metrics, and the
// injected test clients, and it is never torn down. A SOURCE context is one per KubeProvider a
// GitTarget mirrors from, created on first use and torn down when the last such GitTarget is gone;
// whether it talks to the operator's own cluster or a remote is decided by RESOLVING its provider
// (spec.inCluster, where the installation allows it), never by its name.
type clusterContext struct {
	id string

	// configPlane marks the operator's own context (id configPlaneClusterID). It is set at
	// construction and never changes.
	configPlane bool

	// inCluster records that this SOURCE cluster resolved to the operator's own cluster — its
	// KubeProvider sets spec.inCluster and the installation allows it. It is RESOLVED, not inferred from the id: it is
	// false until the first successful resolution, so an unreached provider is treated as remote
	// (fail-closed — a cluster we have not resolved never silently borrows in-cluster
	// credentials). Guarded by clientsMu alongside the config fields below.
	inCluster bool

	// catalog and registry are the "Scan -> Registry" pipeline for this cluster. A CRD
	// installed only on the remote is followable only there — and, more importantly, a type
	// served only locally never resolves for a remote target.
	catalog  *APIResourceCatalog
	registry *typeset.Registry
	// declarations is how the lists and maps of this cluster's types merge (merge_declarations.go).
	declarations mergeDeclarations

	// clientsMu guards the client/config fields below. It is PER CLUSTER: resolving a
	// remote cluster's kubeconfig reads a Secret from the config plane, and a slow apiserver
	// must not block client construction for every other cluster behind one global lock.
	clientsMu sync.Mutex
	// restConfig is nil until the cluster is first reached. configVersion is the version
	// token restConfig was built from; when it changes (a rotated kubeconfig Secret), the
	// cached clients are dropped so the next use rebuilds them. The kubeconfig bytes are
	// never retained — only the built rest.Config and the opaque version token survive.
	restConfig    *rest.Config
	configVersion string
	dynamicClient dynamic.Interface
	// metadataClient lists objects as PartialObjectMetadata: identity and resourceVersion without
	// content, which is all a barrier's list reads.
	metadataClient metadata.Interface
	discovery      apiResourceDiscovery

	// Logging state, edge-triggered per cluster so a degraded remote does not silence the
	// local cluster's transitions and vice versa. catalogReadyOnce synchronizes itself; the
	// two maps are guarded by Manager.resourceCatalogMu.
	catalogReadyOnce      sync.Once
	catalogDegradedLogged map[schema.GroupVersion]struct{}
	typeRefusalsLogged    map[string]string

	// reachable is the runtime reachability the data plane records after a real discovery
	// attempt, projected onto every GitTarget on this cluster as SourceClusterReachable
	// (see stream_readiness.go). It starts Unknown and is guarded by Manager.clustersMu.
	reachable sourceClusterReachability
}

// sourceClusterReachability is the tri-state a source cluster's SourceClusterReachable
// condition projects: Unknown before the first discovery attempt, then True/False after one.
type sourceClusterReachability struct {
	state   sourceClusterReachState
	reason  string
	message string
}

type sourceClusterReachState int

const (
	// reachUnknown is the pre-first-discovery state.
	reachUnknown sourceClusterReachState = iota
	// reachTrue means the last discovery attempt reached the source API.
	reachTrue
	// reachFalse means the last discovery attempt failed to reach the source API.
	reachFalse
)

// SourceClusterReachable reasons, grouped by the state they set (see the design doc's
// "Status and conditions"). The local cluster is reachable by definition; a remote failure
// is classified by what the discovery attempt hit.
const (
	// reasonLocalCluster is the SourceClusterReachable=True reason for an inCluster provider.
	reasonLocalCluster = "LocalCluster"
	// reasonSourceClusterReachable is the SourceClusterReachable=True reason for a remote whose
	// API discovery succeeded.
	reasonSourceClusterReachable = "SourceClusterReachable"
	// reasonSourceClusterUnreachable is DNS/TCP/TLS/timeout — the API server could not be contacted.
	reasonSourceClusterUnreachable = "SourceClusterUnreachable"
	// reasonSourceClusterAuthFailed is a 401 during discovery — the credential was rejected.
	reasonSourceClusterAuthFailed = "SourceClusterAuthenticationFailed"
	// reasonSourceClusterAccessDenied is a 403 during discovery — the identity lacks read access.
	reasonSourceClusterAccessDenied = "SourceClusterAccessDenied"
)

func newClusterContext(id string) *clusterContext {
	return &clusterContext{
		id:                    id,
		catalog:               NewAPIResourceCatalog(),
		registry:              typeset.NewRegistry(),
		catalogDegradedLogged: map[schema.GroupVersion]struct{}{},
		typeRefusalsLogged:    map[string]string{},
	}
}

// isLocal reports whether this context talks to the cluster the operator runs in — either because
// it IS the config plane, or because its KubeProvider resolved to spec.inCluster. It is never a
// test on the provider's name.
func (c *clusterContext) isLocal() bool {
	if c.configPlane {
		return true
	}
	c.clientsMu.Lock()
	defer c.clientsMu.Unlock()
	return c.inCluster
}

// isLocalLocked is isLocal for callers already holding clientsMu.
func (c *clusterContext) isLocalLocked() bool { return c.configPlane || c.inCluster }

// describeCluster renders a cluster id for logs. The config plane has no provider name of its own.
func describeCluster(id string) string {
	if id == configPlaneClusterID {
		return "config-plane"
	}
	return id
}

// cluster returns the context for a cluster id, creating it on first use. The local context
// is created lazily too, which is what lets a zero-value Manager work in tests: its catalog
// is seeded from m.resourceCatalog when a test injected one, so the existing catalog-driven
// resolution keeps working unchanged.
func (m *Manager) cluster(id string) *clusterContext {
	m.clustersMu.Lock()
	defer m.clustersMu.Unlock()
	if m.clusters == nil {
		m.clusters = map[string]*clusterContext{}
	}
	if cc := m.clusters[id]; cc != nil {
		return cc
	}
	cc := newClusterContext(id)
	if id == configPlaneClusterID {
		cc.configPlane = true
		m.seedConfigPlaneLocked(cc)
	} else {
		m.Log.Info("source cluster registered", "clusterID", id)
	}
	m.clusters[id] = cc
	m.publishClusterOrderLocked()
	return cc
}

// seedConfigPlaneLocked wires the config-plane context's catalog to m.resourceCatalog (a test may
// have injected one; otherwise the two are aliased so apiResourceCatalog() and the context see
// the same object) and marks it reachable — the operator runs in it. Must hold clustersMu.
func (m *Manager) seedConfigPlaneLocked(cc *clusterContext) {
	if m.resourceCatalog != nil {
		cc.catalog = m.resourceCatalog
	} else {
		m.resourceCatalog = cc.catalog
	}
	cc.reachable = sourceClusterReachability{state: reachTrue, reason: reasonLocalCluster}
}

// configPlaneCluster is the operator's OWN cluster: where its CRs live, what the API-surface
// trigger informers watch, and what the singleton catalog metrics describe. It is not a source
// cluster and has no KubeProvider — a GitTarget mirrors from a provider, never from this.
func (m *Manager) configPlaneCluster() *clusterContext { return m.cluster(configPlaneClusterID) }

// registryForGitTarget returns the followability registry of the cluster a GitTarget mirrors
// from — its OWN cluster's surface, never a union. A single-cluster GitTarget resolves against
// the one local registry, unchanged.
func (m *Manager) registryForGitTarget(gitDest types.ResourceReference) *typeset.Registry {
	return m.cluster(m.clusterIDForGitTarget(gitDest)).registry
}

// ClusterTypeLookup returns the GVK->GVR resolver the git writer scans a folder's manifests
// with, scoped to ONE source cluster — its own registry. A folder is owned by exactly one
// GitTarget (one materialization), so the writer resolves each document against that
// GitTarget's cluster, never a union: two clusters can validly serve one GVK under different
// GVRs/scopes, and a first-wins union would mis-file or delete manifests. In a single-cluster
// install every target resolves against the one local registry, unchanged. An unknown cluster
// id yields the (possibly unready) context registry, which fails closed via the acceptance gate.
func (m *Manager) ClusterTypeLookup(clusterID string) typeset.Lookup {
	if cc := m.clusterContextByID(clusterID); cc != nil {
		return cc.registry
	}
	return m.cluster(clusterID).registry
}

// activeClusterIDs is every source cluster some GitTarget currently mirrors from, plus the config
// plane. The config plane is always active: the operator's own CRs live there and its catalog arms
// the API-surface trigger informers, so a rule-less install still refreshes it. The source ids come
// from the Declare-time capture (gitTargetClusters), not from the rules — spec.kubeProviderRef
// is immutable and a GitTarget property, so there is no rules-disagree window to reconcile.
func (m *Manager) activeClusterIDs() []string {
	seen := map[string]struct{}{configPlaneClusterID: {}}
	for _, id := range m.watchPlane().clusters {
		seen[id] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// rememberDeclareCapture records everything the GitTarget controller knows and the rule-derived
// watch tables do not: the object UID the data plane keys resume cursors by, the source cluster
// the target mirrors from, and that cluster's audit route. It is the owner's first act in a pass.
func (m *Manager) rememberDeclareCapture(gitDest types.ResourceReference, clusterID, auditRoute string) {
	m.rememberGitTargetUID(gitDest)
	m.rememberGitTargetCluster(gitDest, clusterID)
	m.rememberClusterAuditRoute(clusterID, auditRoute)
}

// rememberGitTargetCluster captures the source cluster a GitTarget mirrors from, keyed by
// GitTarget — the same capture-on-Declare pattern as rememberGitTargetUID. Because
// spec.kubeProviderRef is immutable, this is learned once and never changes for a given
// GitTarget, so there is no per-rule propagation and no cross-rule disagreement window.
func (m *Manager) rememberGitTargetCluster(gitDest types.ResourceReference, clusterID string) {
	m.mutateWatchPlane(func(s *watchPlaneState) bool {
		// Presence, not equality: configPlaneClusterID is the empty string, so an equality check
		// would make declaring the config plane indistinguishable from never having declared —
		// which is exactly the distinction DeclaredSourceCluster exists to report.
		if prior, had := s.clusters[gitDest.Key()]; had && prior == clusterID {
			return false
		}
		s.clusters[gitDest.Key()] = clusterID
		return true
	})
}

// rememberClusterAuditRoute captures the audit route a source cluster's attribution facts are keyed
// under, from (api/v1alpha3).KubeProvider.AuditRoute(). It is keyed by CLUSTER, not by GitTarget:
// the route is a property of the provider, so every GitTarget mirroring from it writes the same
// value and the last Declare wins harmlessly.
//
// Unlike the cluster id, this is MUTABLE — spec.attribution.auditRoute may be edited to correct a
// misconfiguration. The GitTarget controller re-declares on a KubeProvider spec change
// (kubeProviderReadyOrSpecChanged), so an edit lands here without a restart.
func (m *Manager) rememberClusterAuditRoute(clusterID, auditRoute string) {
	if auditRoute == "" {
		return
	}
	m.mutateWatchPlane(func(s *watchPlaneState) bool {
		if s.auditRoutes[clusterID] == auditRoute {
			return false
		}
		s.auditRoutes[clusterID] = auditRoute
		return true
	})
}

// auditRouteForCluster resolves the audit route a source cluster's facts are keyed under. An
// uncaptured cluster falls back to its provider's default route (<namespace>.<name>), exactly what
// AuditRoute() resolves when none is set, so a lookup racing the first Declare reads the same key a
// provider with no auditRoute set would.
func (m *Manager) auditRouteForCluster(clusterID string) string {
	if route := m.watchPlane().auditRoutes[clusterID]; route != "" {
		return route
	}
	return configv1alpha3.DefaultAuditRoute(sourceClusterKey(clusterID))
}

// clusterIDForGitTarget resolves the source cluster of a GitTarget from the Declare-time
// capture, defaulting to the local cluster for a GitTarget that has not declared yet (a
// status read racing the first Declare) or that names no source cluster.
func (m *Manager) clusterIDForGitTarget(gitDest types.ResourceReference) string {
	if id := m.watchPlane().clusters[gitDest.Key()]; id != "" {
		return id
	}
	return configPlaneClusterID
}

// forgetGitTargetCluster drops a deleted GitTarget's captured cluster and tears down that
// cluster's context when it was the last GitTarget mirroring from it. The local context is
// never torn down. Without this a deleted remote GitTarget would leak a discovery client and
// a dynamic client set for the life of the process.
func (m *Manager) forgetGitTargetCluster(gitDest types.ResourceReference) {
	var (
		clusterID       string
		had             bool
		stillReferenced bool
	)
	m.mutateWatchPlane(func(s *watchPlaneState) bool {
		clusterID, had = s.clusters[gitDest.Key()]
		if !had {
			return false
		}
		delete(s.clusters, gitDest.Key())
		for _, id := range s.clusters {
			if id == clusterID {
				stillReferenced = true
				break
			}
		}
		// The captured route dies with the cluster it belongs to, so a provider recreated against a
		// different audit route cannot inherit its predecessor's key.
		if !stillReferenced {
			delete(s.auditRoutes, clusterID)
		}
		return true
	})

	if !had || clusterID == configPlaneClusterID || stillReferenced {
		return
	}
	m.teardownCluster(clusterID)
}

// teardownCluster drops a source cluster's context once no GitTarget references it: its
// clients and catalog/registry are released so a deleted remote GitTarget leaks nothing. The
// config plane is never torn down — it is the operator's own cluster, not a source.
func (m *Manager) teardownCluster(clusterID string) {
	if clusterID == configPlaneClusterID {
		return
	}
	m.clustersMu.Lock()
	defer m.clustersMu.Unlock()
	if _, ok := m.clusters[clusterID]; !ok {
		return
	}
	delete(m.clusters, clusterID)
	m.publishClusterOrderLocked()
	m.Log.Info("source cluster torn down; no GitTarget mirrors from it", "clusterID", clusterID)
}

// recordClusterReachability updates a source cluster's SourceClusterReachable state from the
// outcome of a discovery attempt. Only the CONFIG PLANE is skipped — it is the operator's own
// cluster, reachable by definition and not a source. A source cluster that resolved in-cluster is
// still recorded from its real attempt (it reports reasonLocalCluster on success), because "this
// provider is inCluster" is a resolved fact, not an assumption made from its name. A failure
// class (unreachable / auth / access denied) is derived by classifySourceClusterReachFailure.
func (m *Manager) recordClusterReachability(cc *clusterContext, err error) {
	if cc.configPlane {
		return
	}
	inCluster := cc.isLocal()
	m.clustersMu.Lock()
	defer m.clustersMu.Unlock()
	if err == nil {
		reason := reasonSourceClusterReachable
		if inCluster {
			reason = reasonLocalCluster
		}
		cc.reachable = sourceClusterReachability{state: reachTrue, reason: reason}
		return
	}
	cc.reachable = classifySourceClusterReachFailure(err)
}

// classifySourceClusterReachFailure maps a discovery-attempt error onto the
// SourceClusterReachable reason it should surface. A credential the operator refused to use
// (an unsafe kubeconfig, or an inCluster provider the installation does not list) keeps its own
// reason: nothing was dialed, so calling it unreachable would send the reader to the network. A
// 401 is an authentication failure (the credential was rejected), a 403 is access denied (the
// identity lacks read on discovery), and everything else — DNS, TCP, TLS, timeout — is
// "unreachable". The message carries the raw error so the human fix is legible.
func classifySourceClusterReachFailure(err error) sourceClusterReachability {
	reason := reasonSourceClusterUnreachable
	rej, refused := kubeconfig.AsRejection(err)
	switch {
	case refused:
		reason = rej.Reason
	case apierrors.IsUnauthorized(err):
		reason = reasonSourceClusterAuthFailed
	case apierrors.IsForbidden(err):
		reason = reasonSourceClusterAccessDenied
	}
	return sourceClusterReachability{state: reachFalse, reason: reason, message: err.Error()}
}

// SourceClusterReachableStatus is the kstatus-shaped projection of a source cluster's
// reachability, for the GitTarget controller to set as the SourceClusterReachable condition.
// State is "True" | "False" | "Unknown"; the controller maps it to metav1.ConditionStatus.
type SourceClusterReachableStatus struct {
	State   string
	Reason  string
	Message string
}

// reasonAwaitingDiscovery is the SourceClusterReachable=Unknown reason before the data plane
// has made its first discovery attempt against a remote source cluster.
const reasonAwaitingDiscovery = "AwaitingDiscovery"

// SourceClusterReachable projects a source cluster's runtime reachability for a GitTarget's
// SourceClusterReachable condition. The local cluster is always reachable; a remote is Unknown
// until the data plane's first discovery attempt, then True or False with a classified reason.
func (m *Manager) SourceClusterReachable(clusterID string) SourceClusterReachableStatus {
	r := m.clusterReachability(clusterID)
	switch r.state {
	case reachTrue:
		reason := r.reason
		if reason == "" {
			reason = reasonSourceClusterReachable
		}
		return SourceClusterReachableStatus{State: "True", Reason: reason, Message: r.message}
	case reachFalse:
		return SourceClusterReachableStatus{State: "False", Reason: r.reason, Message: r.message}
	case reachUnknown:
		return SourceClusterReachableStatus{
			State:   "Unknown",
			Reason:  reasonAwaitingDiscovery,
			Message: "source cluster not yet reached; awaiting first discovery",
		}
	default:
		return SourceClusterReachableStatus{State: "Unknown", Reason: reasonAwaitingDiscovery}
	}
}

// clusterReachability returns a snapshot of a cluster's SourceClusterReachable state for
// projection onto its GitTargets. An unknown id is reported Unknown.
func (m *Manager) clusterReachability(clusterID string) sourceClusterReachability {
	if clusterID == configPlaneClusterID {
		return sourceClusterReachability{state: reachTrue, reason: reasonLocalCluster}
	}
	m.clustersMu.Lock()
	defer m.clustersMu.Unlock()
	if cc, ok := m.clusters[clusterID]; ok {
		return cc.reachable
	}
	return sourceClusterReachability{state: reachUnknown}
}

// clusterRESTConfigLocked returns a cluster's rest.Config, resolving it on first use.
//
// It does NOT re-read the kubeconfig Secret when a config is already cached — that read is a
// config-plane API call, and this runs on the watch reconnect path, once per (GitTarget, GVR,
// scope) watch. Rotation is picked up by refreshClusterCredentials on the catalog-refresh
// cadence instead. Must be called with cc.clientsMu held.
func (m *Manager) clusterRESTConfigLocked(ctx context.Context, cc *clusterContext) (*rest.Config, error) {
	if cc.restConfig != nil {
		return cc.restConfig, nil
	}
	if cc.configPlane {
		cfg, err := inClusterRESTConfig()
		if err != nil {
			return nil, err
		}
		cc.restConfig = cfg
		cc.configVersion = inClusterConfigVersion
		return cfg, nil
	}
	cfg, version, inCluster, err := m.resolveSourceConfig(ctx, cc.id)
	if err != nil {
		return nil, err
	}
	cc.restConfig = cfg
	cc.configVersion = version
	cc.inCluster = inCluster
	return cfg, nil
}

// inClusterRESTConfig is the operator's own cluster config, used by the config plane and by any
// KubeProvider the installation allows to set spec.inCluster.
func inClusterRESTConfig() (*rest.Config, error) {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("no REST config for the operator's own cluster: %w", err)
	}
	return cfg, nil
}

// resolveSourceConfig resolves a SOURCE cluster's config from its KubeProvider, and reports
// whether that provider turned out to be in-cluster. This is the ONLY place in-cluster-ness is
// decided for a source cluster: a provider that sets spec.inCluster, and that the installation
// allows, resolves to the operator's own config whatever it is named.
//
// It returns the verdict rather than storing it, because one caller resolves OUTSIDE clientsMu
// (the credential refresh) and must not race the field. The returns are, in order: the config, its
// opaque version token, whether the provider resolved in-cluster, and the error.
func (m *Manager) resolveSourceConfig(
	ctx context.Context,
	clusterID string,
) (*rest.Config, string, bool, error) {
	if m.SourceClusters == nil {
		return nil, "", false, fmt.Errorf(
			"cannot reach source cluster %q: no source-cluster resolver configured", clusterID)
	}
	resolved, version, err := m.SourceClusters.ResolveSourceCluster(ctx, sourceClusterKey(clusterID))
	if err != nil {
		return nil, "", false, fmt.Errorf("resolve source cluster %q: %w", clusterID, err)
	}
	if resolved == nil {
		// The provider sets spec.inCluster and the installation allows it: the operator's own
		// cluster.
		local, localErr := inClusterRESTConfig()
		if localErr != nil {
			return nil, "", false, localErr
		}
		return local, version, true, nil
	}
	return resolved, version, false, nil
}

// refreshClusterCredentials re-resolves a source cluster's credential on the catalog-refresh
// cadence (every 30s and on every rule change), never on the hot watch reconnect path. It is the
// data plane's half of the reconcile model: it does not watch Secrets, it RE-CHECKS them, and a
// changed or vanished value is the moment to clean up. On a value CHANGE (rotation, or a repoint at
// a different server) it rebuilds the cached clients and invalidates the active watches so they
// re-establish on the fresh client; on a definitive LOSS (Secret deleted, key gone, or contents now
// unsafe/unparseable) it drops the clients fail-closed and invalidates the watches so mirroring
// stops — the enqueued reconcile then holds each GitTarget Validated=False. A transient read error
// (slow apiserver, momentary blip) changes nothing: the next refresh retries.
//
// An inCluster source is re-resolved too. Its version is its provider's UID, so a provider deleted
// and recreated under the same name, possibly with the other credential arm, rebuilds the clients
// and re-plans the watches instead of carrying the old object's identity forward; and a provider
// dropped from the installation's allow-list loses the operator's identity on the next refresh.
func (m *Manager) refreshClusterCredentials(ctx context.Context, cc *clusterContext) {
	if cc.configPlane {
		return
	}
	cfg, version, inCluster, err := m.resolveSourceConfig(ctx, cc.id)
	if err != nil {
		if isDefinitiveCredentialFailure(err) && m.dropClusterClients(cc) {
			m.invalidateClusterWatches(cc.id)
		}
		return
	}

	cc.clientsMu.Lock()
	cc.inCluster = inCluster
	if cc.restConfig != nil && version == cc.configVersion {
		cc.clientsMu.Unlock()
		return
	}
	rotated := cc.restConfig != nil
	if rotated {
		m.Log.Info("source cluster kubeconfig changed; rebuilding clients and invalidating watches",
			"clusterID", cc.id, "version", version)
	}
	cc.restConfig = cfg
	cc.configVersion = version
	cc.dynamicClient = nil
	cc.metadataClient = nil
	cc.discovery = nil
	cc.clientsMu.Unlock()

	if rotated {
		m.invalidateClusterWatches(cc.id)
	}
}

// invalidateClusterWatches asks the owner to cancel the active watches of every GitTarget
// mirroring from a cluster, and to replan each one. It is how a credential CHANGE or LOSS is
// cleaned up on the refresh cadence instead of waiting for a chance disconnect. The
// GitTarget->cluster mapping is kept (only the watches are cancelled), so the replan rebuilds each
// target's watch on the freshly-rebuilt client for a rotation, or fails and holds it dirty for a
// revocation. No Secret watch is involved; this rides the existing catalog-refresh loop.
//
// It POSTS rather than tears down, because credential refresh runs one goroutine per remote
// cluster: cancelling streams and dropping watch sets from there would be a second writer of the
// state the owner loop owns. The owner applies it on its next turn, before it plans anything.
func (m *Manager) invalidateClusterWatches(clusterID string) {
	t := m.triggers()
	t.mu.Lock()
	t.invalidatedClusters = append(t.invalidatedClusters, clusterID)
	t.mu.Unlock()
	t.signal()
}

// applyClusterInvalidation is the owner's side: stop every affected target's streams and mark it
// dirty so the next pass re-establishes them.
func (m *Manager) applyClusterInvalidation(clusterID string) {
	affected := make([]types.ResourceReference, 0)
	for key, id := range m.watchPlane().clusters {
		if id == clusterID {
			affected = append(affected, resourceReferenceFromKey(key))
		}
	}
	now := time.Now()
	for _, gitDest := range affected {
		m.forgetGitTargetWatches(gitDest)
		m.enqueueGitTargetReconcile(gitDest)
	}
	t := m.triggers()
	t.mu.Lock()
	for _, gitDest := range affected {
		t.markDirtyLocked(gitDest, TriggerReasonSharedRefresh, now)
	}
	t.mu.Unlock()
}

// resourceReferenceFromKey reconstructs the ResourceReference a gitTargetClusters key encodes. The
// key is ResourceReference.Key() == "namespace/name"; neither a namespace nor a name can contain "/".
func resourceReferenceFromKey(key string) types.ResourceReference {
	namespace, name, _ := strings.Cut(key, "/")
	return types.NewResourceReference(name, namespace)
}

// isDefinitiveCredentialFailure reports whether a source-cluster resolve error means the
// credential is now gone or unusable — as opposed to a transient read error worth retrying. A
// deleted Secret (NotFound) and any kubeconfig RejectionError (key not found, unsafe, or
// unparseable content) are definitive: retrying cannot make them succeed, so the cached clients
// must be dropped rather than reused. Both are unwrapped through the resolver's fmt.Errorf wrapping.
func isDefinitiveCredentialFailure(err error) bool {
	if apierrors.IsNotFound(err) {
		return true
	}
	_, rejected := kubeconfig.AsRejection(err)
	return rejected
}

// dropClusterClients releases a source cluster's cached REST/dynamic/discovery clients under the
// per-cluster lock, forcing the next use to re-resolve the credential and rebuild them. It is the
// fail-closed half of the credential refresh: called when the credential a cluster's clients were
// built from is definitively gone, so a watch reconnect cannot silently reuse a revoked credential.
// It reports whether it actually dropped anything (clients were cached), so the caller invalidates
// the watches only on the transition to gone — not on every subsequent refresh of a still-broken
// cluster.
func (m *Manager) dropClusterClients(cc *clusterContext) bool {
	cc.clientsMu.Lock()
	defer cc.clientsMu.Unlock()
	if cc.restConfig == nil {
		return false
	}
	m.Log.Info("source cluster credential no longer resolvable; dropping cached clients (fail-closed)",
		"clusterID", cc.id)
	cc.restConfig = nil
	cc.configVersion = ""
	cc.dynamicClient = nil
	cc.metadataClient = nil
	cc.discovery = nil
	return true
}

// clusterDynamicClient returns the dynamic client a cluster's watches and lists run on.
func (m *Manager) clusterDynamicClient(ctx context.Context, clusterID string) (dynamic.Interface, error) {
	cc := m.cluster(clusterID)

	// Tests inject a fake client for the local cluster without a REST config at all.
	if cc.isLocal() && m.dynamicClient != nil {
		return m.dynamicClient, nil
	}

	cc.clientsMu.Lock()
	defer cc.clientsMu.Unlock()
	if cc.dynamicClient != nil {
		return cc.dynamicClient, nil
	}
	cfg, err := m.clusterRESTConfigLocked(ctx, cc)
	if err != nil {
		return nil, err
	}
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build dynamic client for cluster %q: %w", describeCluster(clusterID), err)
	}
	cc.dynamicClient = dc
	return dc, nil
}

// errNoMetadataClient is a cluster whose lists can only be taken in full: a test's injected client.
var errNoMetadataClient = errors.New("no metadata client for this cluster")

// clusterMetadataClient returns the client a cluster's metadata-only lists run on.
func (m *Manager) clusterMetadataClient(ctx context.Context, clusterID string) (metadata.Interface, error) {
	cc := m.cluster(clusterID)

	// A test's injected dynamic client has no REST config behind it to build one from.
	if cc.isLocal() && m.dynamicClient != nil {
		return nil, errNoMetadataClient
	}

	cc.clientsMu.Lock()
	defer cc.clientsMu.Unlock()
	if cc.metadataClient != nil {
		return cc.metadataClient, nil
	}
	cfg, err := m.clusterRESTConfigLocked(ctx, cc)
	if err != nil {
		return nil, err
	}
	mc, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build metadata client for cluster %q: %w", describeCluster(clusterID), err)
	}
	cc.metadataClient = mc
	return mc, nil
}

// ApplierDynamicClient returns the client an applier in clusterID is asked through, with that
// KubeProvider's identity, so anything asked through it is asked as that identity and against
// that cluster, never the operator's own. A cluster some GitTarget mirrors from is asked through
// the client its watches already run on.
//
// An applier may also live in a cluster no GitTarget mirrors from, such as a management cluster
// that runs Flux for remote ones. No context is created for such a cluster: clusterDynamicClient
// creates one for any id on first use, and only forgetGitTargetCluster tears one down, when the last
// GitTarget that declared it goes, so a context for an id no GitTarget declared would live for the
// process. The client is built for this call from the provider as it resolves now, and dropped
// with it.
//
// The empty id is the config plane, which is not a KubeProvider, and is refused.
func (m *Manager) ApplierDynamicClient(ctx context.Context, clusterID string) (dynamic.Interface, error) {
	if clusterID == configPlaneClusterID {
		return nil, errors.New("no cluster named: the config plane is not a KubeProvider")
	}
	if m.sourceClusterDeclared(clusterID) {
		return m.clusterDynamicClient(ctx, clusterID)
	}
	dc, _, err := m.SourceDynamicClient(ctx, clusterID)
	return dc, err
}

// SourceDynamicClient returns a dynamic client for the cluster clusterID names, with that KubeProvider's
// identity, built for this call from the provider as it resolves now, and the version of the credential
// it was built from. Never the cached client of a declared cluster: that one is rebuilt only on the
// credential refresh's own cadence, so a caller that restarts on a new version could still be handed the
// old credential. It is what the CommitRequest server watches a cluster's requests through.
func (m *Manager) SourceDynamicClient(ctx context.Context, clusterID string) (dynamic.Interface, string, error) {
	if clusterID == configPlaneClusterID {
		return nil, "", errors.New("no cluster named: the config plane is not a KubeProvider")
	}
	cfg, version, inCluster, err := m.resolveSourceConfig(ctx, clusterID)
	if err != nil {
		return nil, "", err
	}
	// Tests inject a fake client for the local cluster without a REST config at all.
	if inCluster && m.dynamicClient != nil {
		return m.dynamicClient, version, nil
	}
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, "", fmt.Errorf("build dynamic client for cluster %q: %w", describeCluster(clusterID), err)
	}
	return dc, version, nil
}

// SourceDiscovery returns a discovery client for the cluster clusterID names, with that KubeProvider's
// identity, built for this call, and the version of the credential it was built from: what the
// CommitRequest server asks whether the cluster serves the CommitRequest CRD, and whether the credential
// its watch runs on changed. It carries the dial timeout every discovery client here does.
func (m *Manager) SourceDiscovery(
	ctx context.Context, clusterID string,
) (discovery.DiscoveryInterface, string, error) {
	if clusterID == configPlaneClusterID {
		return nil, "", errors.New("no cluster named: the config plane is not a KubeProvider")
	}
	cfg, version, _, err := m.resolveSourceConfig(ctx, clusterID)
	if err != nil {
		return nil, "", err
	}
	dc, err := discovery.NewDiscoveryClientForConfig(discoveryRESTConfig(cfg))
	if err != nil {
		return nil, "", fmt.Errorf("build discovery client for cluster %q: %w", describeCluster(clusterID), err)
	}
	return dc, version, nil
}

// sourceClusterDeclared reports whether any GitTarget's Declare captured this cluster id.
func (m *Manager) sourceClusterDeclared(clusterID string) bool {
	for _, id := range m.watchPlane().clusters {
		if id == clusterID {
			return true
		}
	}
	return false
}

// discoveryRESTConfig returns the config a cluster's discovery client is built from: a COPY of
// the cluster's config carrying a request timeout.
//
// Discovery uses the legacy, non-context ServerGroupsAndResources(), and no config reaching here
// carries a request-level timeout of its own — a source config deliberately does not, because its
// watches must stay open. The copy is what makes the deadline safe: a timeout on the discovery
// client cannot deadline a watch built from the shared config.
//
// Unconditional, LOCAL cluster included. It used to be applied only to a remote, on the reasoning
// that the local API server is never slow. The local path therefore ran the non-context
// ServerGroupsAndResources() with no deadline at all, on whatever goroutine called it, and one
// hung call took that goroutine with it. The copy argument is no weaker for the local cluster.
func discoveryRESTConfig(cfg *rest.Config) *rest.Config {
	discoCfg := rest.CopyConfig(cfg)
	discoCfg.Timeout = sourceClusterDialTimeout
	return discoCfg
}

// clusterDiscovery returns the discovery client backing a cluster's API-resource catalog.
func (m *Manager) clusterDiscovery(ctx context.Context, clusterID string) (apiResourceDiscovery, error) {
	cc := m.cluster(clusterID)

	// Tests inject discovery for the local cluster without a REST config.
	if cc.isLocal() && m.discoveryClient != nil {
		return m.discoveryClient()
	}

	cc.clientsMu.Lock()
	defer cc.clientsMu.Unlock()
	if cc.discovery != nil {
		return cc.discovery, nil
	}
	cfg, err := m.clusterRESTConfigLocked(ctx, cc)
	if err != nil {
		return nil, err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(discoveryRESTConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("create discovery client for cluster %q: %w", describeCluster(clusterID), err)
	}
	cc.discovery = disco
	return disco, nil
}

// orderedClusters returns the live cluster contexts, local first and then remotes sorted by
// id, so per-cluster iteration is deterministic across reconciles.
//
// It reads a snapshot published whenever the cluster set changes, rather than taking
// clustersMu and rebuilding a slice: the git writer's cluster-scoped GVK lookup calls
// clusterContextByID once per document it scans out of a folder, on the branch-worker
// goroutine, and that is no place for a mutex the reconcile loop also holds. Cluster contexts
// are created once and never mutated in place by that path, so handing out the slice is safe.
func (m *Manager) orderedClusters() []*clusterContext {
	if snapshot := m.clusterOrder.Load(); snapshot != nil {
		return *snapshot
	}
	// No cluster has been created yet: force the config plane into existence, which publishes
	// the first snapshot.
	m.configPlaneCluster()
	if snapshot := m.clusterOrder.Load(); snapshot != nil {
		return *snapshot
	}
	return nil
}

// clusterContextByID returns the live context for a cluster id from the published snapshot,
// without taking clustersMu — the read the git writer's cluster-scoped GVK lookup makes. It
// returns nil for an unknown id, which the caller treats as an unready lookup (fail closed).
func (m *Manager) clusterContextByID(id string) *clusterContext {
	for _, cc := range m.orderedClusters() {
		if cc.id == id {
			return cc
		}
	}
	return nil
}

// publishClusterOrderLocked recomputes the ordered snapshot. Must be called with clustersMu
// held, from the two places that add or remove a cluster.
func (m *Manager) publishClusterOrderLocked() {
	ids := make([]string, 0, len(m.clusters))
	for id := range m.clusters {
		ids = append(ids, id)
	}
	// Sort deterministically with the config plane first, then source clusters by name, so a
	// status read sees a stable order.
	sort.Slice(ids, func(i, j int) bool {
		if (ids[i] == configPlaneClusterID) != (ids[j] == configPlaneClusterID) {
			return ids[i] == configPlaneClusterID
		}
		return ids[i] < ids[j]
	})
	out := make([]*clusterContext, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.clusters[id])
	}
	m.clusterOrder.Store(&out)
}

// ClusterResourcesSelectedFor is what the watch planner selects, in the cluster target mirrors from,
// for a ClusterWatchRule item: the same matching collectClusterWatchRuleSelections does, versions and
// the omitted-apiGroups ambiguity rule included, so the compile checks against the grant exactly the
// types the rule would watch. It selects nothing until the target's cluster has been captured.
func (m *Manager) ClusterResourcesSelectedFor(target configv1alpha3.GitTarget) ClusterResourceSelection {
	ref := types.NewResourceReference(target.Name, target.Namespace)
	return func(item configv1alpha3.ClusterResourceRule) []schema.GroupResource {
		clusterID, captured := m.watchPlane().clusters[ref.Key()]
		if !captured {
			return nil
		}
		cc := m.clusterContextByID(clusterID)
		if cc == nil {
			return nil
		}
		matched := matchClusterRuleItem(cc.registry.Followable(), item.APIGroups, item.APIVersions, item.Resources)
		selected := make([]schema.GroupResource, 0, len(matched))
		for _, rec := range matched {
			selected = append(selected, rec.Identity.GVR.GroupResource())
		}
		return selected
	}
}

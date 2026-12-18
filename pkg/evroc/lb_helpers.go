// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	evroc "github.com/evroc-oss/evroc-go-sdk"
	"github.com/evroc-oss/evroc-go-sdk/loadbalancer"
	lbtypes "github.com/evroc-oss/evroc-go-sdk/types/loadbalancer"

	ccmconfig "github.com/evroc-oss/evroc-ccm-driver/pkg/config"
)

func lbPoolName(lbName string) string {
	return lbName + "-pool"
}

func lbBackendServiceName(lbName, listenerName string) string {
	return lbName + "-" + listenerName + "-svc"
}

func lbRouteName(lbName, listenerName string) string {
	return lbName + "-" + listenerName + "-route"
}

// localHealthCheckPath is the path kube-proxy serves on a service's
// healthCheckNodePort. It returns 200 only when the node has a local endpoint.
const localHealthCheckPath = "/healthz"

type listenerInput struct {
	Name         string
	FrontendPort int32
	BackendPort  int32
}

// lbEnsureOptions carries everything needed to reconcile the load balancer
// and its sub-resources.
type lbEnsureOptions struct {
	Owner resourceOwner

	// Name is the name of the load balancer the CCM owns for the service, and
	// the base of the names of its pool, backend services and routes. With
	// SharedLoadBalancer set no load balancer of that name exists, and Name
	// only names the other resources.
	Name        string
	PublicIPRef string
	Listeners   []listenerInput
	BackendRefs []string

	// ProxyProtocol enables the PROXY protocol on every backend service, so
	// backends can recover the client's address. Off unless the service opts in.
	ProxyProtocol bool

	// HealthCheckPort, when non-zero, is the node port every backend service
	// health checks instead of its traffic port. HealthCheckPath, when set,
	// makes the check an HTTP GET of that path instead of a TCP connect. Both
	// are set for externalTrafficPolicy: Local, where kube-proxy answers 200
	// on /healthz of the healthCheckNodePort only on nodes that have a local
	// endpoint, so the load balancer stops sending traffic to nodes that would
	// drop it. Otherwise they come from the health check annotations.
	HealthCheckPort int32
	HealthCheckPath string

	// HealthCheckHost overrides the HTTP Host header. Empty uses the platform default.
	HealthCheckHost string

	// HealthCheckDisableProxyProtocol keeps kube-proxy probes plain HTTP under Local.
	HealthCheckDisableProxyProtocol bool

	// TLSHostnames, when set, makes every listener a TLS passthrough listener
	// with a TLS route matching these hostnames against the server name (SNI)
	// the client sends, instead of a TCP listener with an L4 route.
	TLSHostnames []string

	// SharedLoadBalancer, when set, names an existing load balancer that this
	// CCM does not own. No load balancer is created: the TLS routes are added
	// to its TLS listeners instead. Requires TLSHostnames.
	SharedLoadBalancer string

	// BackendStackType controls how the load balancer connects to nodes.
	BackendStackType string

	// BackendNetwork pins the load balancer to the explicitly configured VPC
	// and zone/subnet pairs. When nil the platform applies its defaults.
	BackendNetwork *lbtypes.LoadbalancerSpecBackendNetwork

	FrontendNetwork *lbtypes.LoadbalancerSpecFrontendNetwork
	Internal        bool
}

// lbIsInternal treats an omitted scheme as external.
func lbIsInternal(lb *lbtypes.Loadbalancer) bool {
	return lb != nil && lb.Spec.Scheme != nil && *lb.Spec.Scheme == lbtypes.Internal
}

// lbNotReadyReason describes the Ready condition, or returns "" without one.
func lbNotReadyReason(lb *lbtypes.Loadbalancer) string {
	if lb.Status.Conditions == nil {
		return ""
	}
	for _, c := range *lb.Status.Conditions {
		if c.Type == "Ready" {
			return fmt.Sprintf("%s (%s)", c.Message, c.Reason)
		}
	}
	return ""
}

func lbSchemeName(internal bool) string {
	if internal {
		return "Internal"
	}
	return "External"
}

func lbCheckScheme(name string, existing *lbtypes.Loadbalancer, wantInternal bool) error {
	if lbIsInternal(existing) == wantInternal {
		return nil
	}
	return fmt.Errorf("load balancer %q is %s but the Service asks for %s; the scheme of a load balancer cannot change, "+
		"so delete the Service and create it again",
		name, lbSchemeName(!wantInternal), lbSchemeName(wantInternal))
}

// The SDK sorts subnets by zone so requests are deterministic.
func lbBackendNetwork(vpcRef string, subnetRefsByZone map[string]string) *lbtypes.LoadbalancerSpecBackendNetwork {
	return loadbalancer.NewLoadBalancerBuilder("").WithBackendNetwork(vpcRef, subnetRefsByZone).Build().Spec.BackendNetwork
}

func lbFrontendNetwork(backend *lbtypes.LoadbalancerSpecBackendNetwork) *lbtypes.LoadbalancerSpecFrontendNetwork {
	if backend == nil {
		return nil
	}
	return &lbtypes.LoadbalancerSpecFrontendNetwork{
		VpcRef:  backend.VpcRef,
		Subnets: slices.Clone(backend.Subnets),
	}
}

// lbCheckExisting verifies ownership and immutable fields after a create conflict.
func lbCheckExisting(ctx context.Context, client *loadbalancer.Client, owner resourceOwner, name string, opts lbEnsureOptions) error {
	existing, err := client.LoadBalancers().Get(ctx, name)
	if err != nil {
		return err
	}
	if err := owner.check(name, resourceLabels(existing.Metadata.UserLabels)); err != nil {
		return err
	}
	if err := lbCheckScheme(name, existing, opts.Internal); err != nil {
		return err
	}
	if opts.Internal {
		return lbCheckNetworks(name, existing, opts.BackendNetwork, opts.FrontendNetwork)
	}
	return nil
}

func lbEnsure(ctx context.Context, client *loadbalancer.Client, opts lbEnsureOptions) (*lbtypes.Loadbalancer, error) {
	// The pool, backend services and routes are named after the service's own
	// load balancer name, even when there is no such load balancer because the
	// service is attached to a shared one.
	resourceBaseName := opts.Name
	poolName := lbPoolName(resourceBaseName)
	owner := opts.Owner

	_, err := loadbalancer.NewBackendPoolBuilder(poolName).
		WithLabels(opts.Owner.labels()).
		WithBackendRefs(opts.BackendRefs).
		Create(ctx, client.BackendPools())
	if errors.Is(err, evroc.ErrConflict) {
		if err := owner.checkLBResource(ctx, client, "backendPool", poolName); err != nil {
			return nil, err
		}
		_, err = client.BackendPools().Patch(ctx, poolName, map[string]any{
			"spec": map[string]any{"backendRefs": opts.BackendRefs},
		})
	}
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile backend pool: %w", err)
	}

	var lbListeners []lbtypes.LoadbalancerSpecListenersItem
	sharedRouteRefs := map[int32]string{}
	for _, l := range opts.Listeners {
		svcName := lbBackendServiceName(resourceBaseName, l.Name)
		ipProtocol := lbtypes.IPv4
		if opts.BackendStackType == ccmconfig.StackTypeIPv6Only {
			ipProtocol = lbtypes.IPv6
		}
		svcBuilder := loadbalancer.NewBackendServiceBuilder(svcName).
			WithLabels(opts.Owner.labels()).
			WithPort(l.BackendPort).
			WithIPProtocol(ipProtocol).
			WithHealthCheckPort(opts.HealthCheckPort).
			WithHealthCheckDisableProxyProtocol(opts.HealthCheckDisableProxyProtocol).
			WithBackendPoolRef(client.BackendPoolRef(poolName))
		if opts.HealthCheckPath != "" {
			svcBuilder = svcBuilder.WithHTTPHealthCheck(opts.HealthCheckPath)
		} else {
			svcBuilder = svcBuilder.WithTCPHealthCheck()
		}
		svcReq := svcBuilder.Build()
		if opts.HealthCheckHost != "" && svcReq.Spec.HealthCheck.Http != nil {
			host := opts.HealthCheckHost
			svcReq.Spec.HealthCheck.Http.Host = &host
		}
		proxy := opts.ProxyProtocol
		svcReq.Spec.ProxyProtocol = &proxy
		_, err := client.BackendServices().Create(ctx, svcReq)
		if errors.Is(err, evroc.ErrConflict) {
			if err := owner.checkLBResource(ctx, client, "backendService", svcName); err != nil {
				return nil, err
			}
			// Clear the previous check type and overrides when the traffic policy changes.
			hc := svcReq.Spec.HealthCheck
			hcPatch := map[string]any{
				"disableProxyProtocol": hc.DisableProxyProtocol,
				"targetPort":           hc.TargetPort,
				"tcp":                  hc.Tcp,
				"http":                 nil,
			}
			if hc.Http != nil {
				hcPatch["http"] = map[string]any{"path": hc.Http.Path, "host": hc.Http.Host}
			}
			_, err = client.BackendServices().Patch(ctx, svcName, map[string]any{
				"spec": map[string]any{
					"backendPoolRef":      svcReq.Spec.BackendPoolRef,
					"healthCheck":         hcPatch,
					"ipProtocolSelection": svcReq.Spec.IpProtocolSelection,
					"port":                svcReq.Spec.Port,
					"proxyProtocol":       svcReq.Spec.ProxyProtocol,
				},
			})
		}
		if err != nil {
			return nil, fmt.Errorf("failed to reconcile backend service %q: %w", svcName, err)
		}

		routeName := lbRouteName(resourceBaseName, l.Name)
		protocol, routeRef := lbtypes.TCP, client.L4RouteRef(routeName)
		if len(opts.TLSHostnames) > 0 {
			protocol, routeRef = lbtypes.TLS, client.TLSRouteRef(routeName)
			routeReq := loadbalancer.NewTLSRouteBuilder(routeName).
				WithLabels(opts.Owner.labels()).
				WithHostnames(opts.TLSHostnames...).
				WithBackendServiceRef(client.BackendServiceRef(svcName)).
				Build()
			_, err = client.TLSRoutes().Create(ctx, routeReq)
			if errors.Is(err, evroc.ErrConflict) {
				if err := owner.checkLBResource(ctx, client, "tlsRoute", routeName); err != nil {
					return nil, err
				}
				_, err = client.TLSRoutes().Patch(ctx, routeName, map[string]any{
					"spec": routeReq.Spec,
				})
			}
			if err != nil {
				return nil, fmt.Errorf("failed to reconcile TLS route %q: %w", routeName, err)
			}
		} else {
			routeReq := loadbalancer.NewL4RouteBuilder(routeName).
				WithLabels(opts.Owner.labels()).
				WithBackendServiceRef(client.BackendServiceRef(svcName)).
				Build()
			_, err = client.L4Routes().Create(ctx, routeReq)
			if errors.Is(err, evroc.ErrConflict) {
				if err := owner.checkLBResource(ctx, client, "l4Route", routeName); err != nil {
					return nil, err
				}
				_, err = client.L4Routes().Patch(ctx, routeName, map[string]any{
					"spec": routeReq.Spec,
				})
			}
			if err != nil {
				return nil, fmt.Errorf("failed to reconcile L4 route %q: %w", routeName, err)
			}
		}

		if opts.SharedLoadBalancer != "" {
			sharedRouteRefs[l.FrontendPort] = routeRef
		}

		name := l.Name
		routeRefs := []string{routeRef}
		lbListeners = append(lbListeners, lbtypes.LoadbalancerSpecListenersItem{
			Name:      &name,
			Protocol:  protocol,
			Port:      l.FrontendPort,
			RouteRefs: &routeRefs,
		})
	}

	// Routes left on another load balancer by an earlier shared configuration
	// are removed even when the service no longer uses one.
	shared, err := lbSyncSharedRoutes(ctx, client, resourceBaseName, opts.SharedLoadBalancer, sharedRouteRefs)
	if err != nil {
		return nil, err
	}

	result := shared
	if opts.SharedLoadBalancer == "" {
		result, err = lbEnsureOwned(ctx, client, opts, lbListeners)
		if err != nil {
			return nil, err
		}
	}

	// Returning a cleanup error makes the Kubernetes service controller retry
	// the full, idempotent reconciliation, including stale-resource discovery.
	if err := lbDeleteStalePortResources(ctx, client, resourceBaseName, opts.Listeners, len(opts.TLSHostnames) > 0, opts.Owner); err != nil {
		return nil, err
	}
	return result, nil
}

// lbEnsureOwned creates or updates the load balancer this CCM owns for the
// service.
func lbEnsureOwned(ctx context.Context, client *loadbalancer.Client, opts lbEnsureOptions, lbListeners []lbtypes.LoadbalancerSpecListenersItem) (*lbtypes.Loadbalancer, error) {
	lbName := opts.Name
	builder := loadbalancer.NewLoadBalancerBuilder(lbName).
		WithLabels(opts.Owner.labels())
	if !opts.Internal {
		builder = builder.WithPublicIPRef(opts.PublicIPRef)
	}
	for _, l := range lbListeners {
		builder = builder.WithListener(l)
	}

	lbReq := builder.Build()
	if opts.BackendNetwork != nil {
		lbReq.Spec.BackendNetwork = opts.BackendNetwork
	}
	if opts.Internal {
		scheme := lbtypes.Internal
		lbReq.Spec.Scheme = &scheme
		if opts.FrontendNetwork == nil {
			opts.FrontendNetwork = lbFrontendNetwork(opts.BackendNetwork)
		}
		lbReq.Spec.FrontendNetwork = opts.FrontendNetwork
	}
	created, err := client.LoadBalancers().Create(ctx, lbReq)
	if errors.Is(err, evroc.ErrConflict) {
		if err := lbCheckExisting(ctx, client, opts.Owner, lbName, opts); err != nil {
			return nil, err
		}
		// The API only accepts scheme and networks on creation.
		spec := map[string]any{"listeners": lbListeners}
		if !opts.Internal {
			spec["publicIPRef"] = opts.PublicIPRef
		}
		created, err = client.LoadBalancers().Patch(ctx, lbName, map[string]any{"spec": spec})
	}
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile load balancer: %w", err)
	}

	return created, nil
}

// sharedLBMu serializes this process's edits of shared load balancers. Every
// service attached to one rewrites the same listener list.
var sharedLBMu sync.Mutex

// sharedLBPatchAttempts bounds the retries when another writer changes a
// shared load balancer between the read and the patch.
const sharedLBPatchAttempts = 5

// lbSyncSharedRoutes makes the service's TLS routes referenced by exactly the
// TLS listeners of the shared load balancer, keyed by listener port, and by no
// other load balancer. An empty shared name only removes references, which is
// what deletion needs.
// It returns the shared load balancer, or nil when there is none.
//
// The CCM does not own a shared load balancer: it never creates, deletes or
// relabels one, and it only adds or removes references to its own routes.
func lbSyncSharedRoutes(ctx context.Context, client *loadbalancer.Client, resourceBaseName, shared string, routeRefs map[int32]string) (*lbtypes.Loadbalancer, error) {
	sharedLBMu.Lock()
	defer sharedLBMu.Unlock()

	lbs, err := client.LoadBalancers().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list load balancers: %w", err)
	}
	for _, item := range lbs.Items {
		name := item.Metadata.Id
		// Skip the service's dedicated load balancer: its listeners reference these
		// same routes on purpose. Skip the shared one: it is patched below.
		if name == resourceBaseName || name == shared {
			continue
		}
		// Check the listed copy first: patching re-reads the load balancer, and
		// almost none of them reference this service's routes.
		if _, changed, err := sharedListeners(item.Spec.Listeners, resourceBaseName, nil); err != nil {
			return nil, fmt.Errorf("load balancer %q: %w", name, err)
		} else if !changed {
			continue
		}
		if _, err := lbPatchSharedRoutes(ctx, client, name, resourceBaseName, nil); err != nil {
			return nil, err
		}
	}
	if shared == "" {
		return nil, nil
	}
	return lbPatchSharedRoutes(ctx, client, shared, resourceBaseName, routeRefs)
}

// lbSharedAttachments returns the load balancers, other than the service's
// own, whose listeners reference any of the service's routes.
func lbSharedAttachments(ctx context.Context, client *loadbalancer.Client, resourceBaseName string) ([]string, error) {
	lbs, err := client.LoadBalancers().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list load balancers: %w", err)
	}
	var attached []string
	for _, item := range lbs.Items {
		// Skip the service's own load balancer, which is named resourceBaseName.
		if item.Metadata.Id == resourceBaseName || item.Spec.Listeners == nil {
			continue
		}
		if slices.ContainsFunc(*item.Spec.Listeners, func(l lbtypes.LoadbalancerSpecListenersItem) bool {
			return l.RouteRefs != nil && slices.ContainsFunc(*l.RouteRefs, func(ref string) bool { return isOwnedTLSRouteRef(ref, resourceBaseName) })
		}) {
			attached = append(attached, item.Metadata.Id)
		}
	}
	return attached, nil
}

// lbPatchSharedRoutes rewrites the listeners of one shared load balancer. The
// patch carries the resource version it was computed from, so a concurrent
// change by another writer is retried rather than overwritten.
func lbPatchSharedRoutes(ctx context.Context, client *loadbalancer.Client, name, resourceBaseName string, routeRefs map[int32]string) (*lbtypes.Loadbalancer, error) {
	var err error
	for range sharedLBPatchAttempts {
		// Read it again on every attempt: a conflict means another writer changed it.
		var sharedLB *lbtypes.Loadbalancer
		sharedLB, err = client.LoadBalancers().Get(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("failed to get shared load balancer %q: %w", name, err)
		}
		listeners, changed, lerr := sharedListeners(sharedLB.Spec.Listeners, resourceBaseName, routeRefs)
		if lerr != nil {
			return nil, fmt.Errorf("shared load balancer %q: %w", name, lerr)
		}
		if !changed {
			return sharedLB, nil
		}
		var patched *lbtypes.Loadbalancer
		patched, err = client.LoadBalancers().Patch(ctx, name, map[string]any{
			"metadata": map[string]any{"resourceVersion": sharedLB.Metadata.ResourceVersion},
			"spec":     map[string]any{"listeners": listeners},
		})
		if err == nil {
			return patched, nil
		}
		if !errors.Is(err, evroc.ErrConflict) {
			break
		}
	}
	return nil, fmt.Errorf("failed to update the listeners of shared load balancer %q: %w", name, err)
}

// sharedListeners returns the listeners with the service's route references
// brought in line with routeRefs, which maps a listener port to the TLS route
// it must reference. It reports whether anything changed.
//
// References to other services' routes are kept as they are, and so is the
// service's own reference when it is already present: rewriting it at the end
// would make services sharing a listener reorder each other's references on
// every reconciliation, and patch the load balancer each time.
func sharedListeners(existing *[]lbtypes.LoadbalancerSpecListenersItem, resourceBaseName string, routeRefs map[int32]string) ([]lbtypes.LoadbalancerSpecListenersItem, bool, error) {
	var listeners []lbtypes.LoadbalancerSpecListenersItem
	if existing != nil {
		listeners = *existing
	}
	pending := maps.Clone(routeRefs)
	result := make([]lbtypes.LoadbalancerSpecListenersItem, 0, len(listeners))
	changed := false
	for _, listener := range listeners {
		want, wanted := pending[listener.Port]
		if wanted && listener.Protocol != lbtypes.TLS {
			return nil, false, fmt.Errorf("the listener on port %d is %s, not TLS", listener.Port, listener.Protocol)
		}
		delete(pending, listener.Port)

		var current []string
		if listener.RouteRefs != nil {
			current = *listener.RouteRefs
		}
		refs := make([]string, 0, len(current)+1)
		for _, ref := range current {
			if !isOwnedTLSRouteRef(ref, resourceBaseName) || (wanted && ref == want) {
				refs = append(refs, ref)
			}
		}
		if wanted && !slices.Contains(refs, want) {
			refs = append(refs, want)
		}
		if !slices.Equal(refs, current) {
			changed = true
			listener.RouteRefs = &refs
		}
		result = append(result, listener)
	}
	if len(pending) > 0 {
		return nil, false, fmt.Errorf("no TLS listener on port %d", slices.Min(slices.Collect(maps.Keys(pending))))
	}
	return result, changed, nil
}

// isOwnedTLSRouteRef reports whether ref names a TLS route of the service
// whose resources are named after resourceBaseName.
func isOwnedTLSRouteRef(ref, resourceBaseName string) bool {
	return strings.Contains(ref, "/tlsRoutes/") && isOwnedListenerResource(path.Base(ref), resourceBaseName, "-route")
}

// lbDeleteStalePortResources removes the routes and backend services left by
// deleted or renamed Service ports. Discovery also catches resources from a
// partially completed reconcile.
// A service with its own load balancer switches between TCP and TLS listeners
// when the TLS hostnames annotation is added or removed; a service on a shared
// load balancer is always TLS. L4 and TLS routes share their names, so the
// switch leaves every route of the other kind stale.
func lbDeleteStalePortResources(ctx context.Context, client *loadbalancer.Client, resourceBaseName string, listeners []listenerInput, tls bool, owner resourceOwner) error {
	desiredL4Routes := make(map[string]bool, len(listeners))
	desiredTLSRoutes := make(map[string]bool, len(listeners))
	desiredServices := make(map[string]bool, len(listeners))
	for _, listener := range listeners {
		if tls {
			desiredTLSRoutes[lbRouteName(resourceBaseName, listener.Name)] = true
		} else {
			desiredL4Routes[lbRouteName(resourceBaseName, listener.Name)] = true
		}
		desiredServices[lbBackendServiceName(resourceBaseName, listener.Name)] = true
	}

	var errs []error
	routes, err := client.L4Routes().List(ctx, owner)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to list L4 routes: %w", err))
	} else {
		for _, route := range routes.Items {
			name := route.Metadata.Id
			if isOwnedListenerResource(name, resourceBaseName, "-route") && !desiredL4Routes[name] {
				if err := owner.deleteLBResource(ctx, client, "l4Route", name); err != nil && !isNotFound(err) {
					errs = append(errs, fmt.Errorf("failed to delete stale L4 route %q: %w", name, err))
				}
			}
		}
	}

	tlsRoutes, err := client.TLSRoutes().List(ctx, owner)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to list TLS routes: %w", err))
	} else {
		for _, route := range tlsRoutes.Items {
			name := route.Metadata.Id
			if isOwnedListenerResource(name, resourceBaseName, "-route") && !desiredTLSRoutes[name] {
				if err := owner.deleteLBResource(ctx, client, "tlsRoute", name); err != nil && !isNotFound(err) {
					errs = append(errs, fmt.Errorf("failed to delete stale TLS route %q: %w", name, err))
				}
			}
		}
	}

	services, err := client.BackendServices().List(ctx, owner)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to list backend services: %w", err))
	} else {
		for _, service := range services.Items {
			name := service.Metadata.Id
			if isOwnedListenerResource(name, resourceBaseName, "-svc") && !desiredServices[name] {
				if err := owner.deleteLBResource(ctx, client, "backendService", name); err != nil && !isNotFound(err) {
					errs = append(errs, fmt.Errorf("failed to delete stale backend service %q: %w", name, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

func isOwnedListenerResource(name, lbName, suffix string) bool {
	return strings.HasPrefix(name, lbName+"-") && strings.HasSuffix(name, suffix)
}

// lbHasDependents also discovers listeners removed from the Service spec.
// Any discovery error must prevent the caller from declaring cleanup complete.
func lbHasDependents(ctx context.Context, client *loadbalancer.Client, name string, owner resourceOwner) (bool, error) {
	if pool, err := client.BackendPools().Get(ctx, lbPoolName(name)); err == nil {
		return true, owner.check(pool.Metadata.Id, resourceLabels(pool.Metadata.UserLabels))
	} else if !isNotFound(err) {
		return false, fmt.Errorf("failed to check backend pool: %w", err)
	}
	routes, err := client.L4Routes().List(ctx, owner)
	if err != nil {
		return false, fmt.Errorf("failed to discover L4 routes: %w", err)
	}
	for _, route := range routes.Items {
		if isOwnedListenerResource(route.Metadata.Id, name, "-route") {
			return true, owner.check(route.Metadata.Id, resourceLabels(route.Metadata.UserLabels))
		}
	}
	tlsRoutes, err := client.TLSRoutes().List(ctx, owner)
	if err != nil {
		return false, fmt.Errorf("failed to discover TLS routes: %w", err)
	}
	for _, route := range tlsRoutes.Items {
		if isOwnedListenerResource(route.Metadata.Id, name, "-route") {
			return true, owner.check(route.Metadata.Id, resourceLabels(route.Metadata.UserLabels))
		}
	}
	services, err := client.BackendServices().List(ctx, owner)
	if err != nil {
		return false, fmt.Errorf("failed to discover backend services: %w", err)
	}
	for _, service := range services.Items {
		if isOwnedListenerResource(service.Metadata.Id, name, "-svc") {
			return true, owner.check(service.Metadata.Id, resourceLabels(service.Metadata.UserLabels))
		}
	}
	return false, nil
}

// lbCleanup tears down the load balancer and discovers and removes all of its
// sub-resources, including fragments not present in the Service specification.
//
// Discovery is by deterministic name rather than by walking the load
// balancer's listeners. A partially created load balancer is the common case
// that leaks: if creation failed after the backend pool, service, or route
// were made but before the load balancer itself, walking the (missing) load
// balancer would find nothing and the sub-resources would be orphaned forever,
// still costing money. The names are all derived from the load balancer name
// and the service's listeners, so they can be reconstructed here without the
// load balancer being present.
//
// listenerNames are the per-port listener names (see listenerName). They let
// deletion attempt the known resource names even if collection discovery
// fails; successful discovery adds any other fragments that actually exist.
func lbCleanup(ctx context.Context, client *loadbalancer.Client, lbName string, listenerNames []string, owner resourceOwner) error {
	// Delete top-down: each resource is referenced by the one above it. Every
	// delete tolerates NotFound, so tearing down a partially created or
	// already-partially-deleted load balancer is safe and idempotent.
	var errs []error
	recordError := func(operation string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to %s: %w", operation, err))
		}
	}
	deleteResource := func(what string, err error) {
		if !isNotFound(err) {
			recordError("delete "+what, err)
		}
	}

	// A shared load balancer must stop referencing the routes before they are
	// deleted. Stop here on failure so the routes stay valid for its listeners.
	if _, err := lbSyncSharedRoutes(ctx, client, lbName, "", nil); err != nil {
		return err
	}

	deleteResource(fmt.Sprintf("load balancer %q", lbName), owner.deleteLBResource(ctx, client, "loadBalancer", lbName))

	// Seed the deletion sets with names that can be reconstructed from the
	// Service. List failures are still returned, but do not prevent these
	// known resources from being deleted on the same attempt.
	routesToDelete := make(map[string]bool, len(listenerNames))
	tlsRoutesToDelete := make(map[string]bool, len(listenerNames))
	servicesToDelete := make(map[string]bool, len(listenerNames))
	for _, listenerName := range listenerNames {
		tlsRoutesToDelete[lbRouteName(lbName, listenerName)] = true
		routesToDelete[lbRouteName(lbName, listenerName)] = true
		servicesToDelete[lbBackendServiceName(lbName, listenerName)] = true
	}

	// Include discovered resources so ports removed from the Service, or a
	// reconcile interrupted before the LoadBalancer was created, are cleaned up.
	if routes, err := client.L4Routes().List(ctx, owner); err != nil {
		recordError("list L4 routes for discovery", err)
	} else {
		for _, route := range routes.Items {
			if isOwnedListenerResource(route.Metadata.Id, lbName, "-route") {
				routesToDelete[route.Metadata.Id] = true
			}
		}
	}
	if routes, err := client.TLSRoutes().List(ctx, owner); err != nil {
		recordError("list TLS routes for discovery", err)
	} else {
		for _, route := range routes.Items {
			if isOwnedListenerResource(route.Metadata.Id, lbName, "-route") {
				tlsRoutesToDelete[route.Metadata.Id] = true
			}
		}
	}
	if services, err := client.BackendServices().List(ctx, owner); err != nil {
		recordError("list backend services for discovery", err)
	} else {
		for _, service := range services.Items {
			if isOwnedListenerResource(service.Metadata.Id, lbName, "-svc") {
				servicesToDelete[service.Metadata.Id] = true
			}
		}
	}

	for routeName := range routesToDelete {
		deleteResource(fmt.Sprintf("L4 route %q", routeName), owner.deleteLBResource(ctx, client, "l4Route", routeName))
	}
	for routeName := range tlsRoutesToDelete {
		deleteResource(fmt.Sprintf("TLS route %q", routeName), owner.deleteLBResource(ctx, client, "tlsRoute", routeName))
	}
	for serviceName := range servicesToDelete {
		deleteResource(fmt.Sprintf("backend service %q", serviceName), owner.deleteLBResource(ctx, client, "backendService", serviceName))
	}

	poolName := lbPoolName(lbName)
	deleteResource(fmt.Sprintf("backend pool %q", poolName), owner.deleteLBResource(ctx, client, "backendPool", poolName))

	return errors.Join(errs...)
}

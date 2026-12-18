// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	evroc "github.com/evroc-oss/evroc-go-sdk"
	"github.com/evroc-oss/evroc-go-sdk/loadbalancer"
	"github.com/evroc-oss/evroc-go-sdk/networking"
	lbtypes "github.com/evroc-oss/evroc-go-sdk/types/loadbalancer"
	networkingtypes "github.com/evroc-oss/evroc-go-sdk/types/networking"
	v1 "k8s.io/api/core/v1"

	ccmconfig "github.com/evroc-oss/evroc-ccm-driver/pkg/config"
)

const (
	annotationPublicIPRef = "ccm.evroc.com/public-ip-ref"
	managedLBPrefix       = "ccm-"

	publicIPWaitTimeout     = 5 * time.Minute
	loadBalancerWaitTimeout = 5 * time.Minute
)

// lbClient abstracts the LoadBalancer operations for testability.
type lbClient interface {
	Ensure(ctx context.Context, opts lbEnsureOptions) (*lbtypes.Loadbalancer, error)
	WaitForReady(ctx context.Context, name string, timeout time.Duration) (*lbtypes.Loadbalancer, error)
	Delete(ctx context.Context, lbName string, listenerNames []string) error
	GetLB(ctx context.Context, name string) (*lbtypes.Loadbalancer, error)
	HasDependents(ctx context.Context, name string) (bool, error)
	SharedAttachments(ctx context.Context, lbName string) ([]string, error)
}

// publicIPService abstracts PublicIP operations for testability.
type publicIPService interface {
	Create(ctx context.Context, request *networkingtypes.PublicIPRequest) (*networkingtypes.PublicIP, error)
	Get(ctx context.Context, name string) (*networkingtypes.PublicIP, error)
	Delete(ctx context.Context, name string) error
	WaitForReady(ctx context.Context, name string, timeout time.Duration, opts ...networking.WaiterOption) (*networkingtypes.PublicIP, error)
}

// loadBalancer implements cloudprovider.LoadBalancer.
type loadBalancer struct {
	lb      lbClient
	ips     publicIPService
	subnets subnetService
	config  *ccmconfig.Config
	logger  *slog.Logger
}

func newLoadBalancer(lbCl *loadbalancer.Client, netCl *evroc.Client, cfg *ccmconfig.Config, logger *slog.Logger) *loadBalancer {
	return &loadBalancer{
		lb:      &sdkLBClient{client: lbCl, owner: resourceOwner(cfg.CCMIdentifier())},
		ips:     netCl.Networking().PublicIPs(),
		subnets: netCl.Networking().Subnets(),
		config:  cfg,
		logger:  logger.With("subsystem", "loadbalancer"),
	}
}

// sdkLBClient wraps loadbalancer.Client to satisfy the lbClient interface.
type sdkLBClient struct {
	owner  resourceOwner
	client *loadbalancer.Client
}

func (s *sdkLBClient) Ensure(ctx context.Context, opts lbEnsureOptions) (*lbtypes.Loadbalancer, error) {
	opts.Owner = s.owner
	return lbEnsure(ctx, s.client, opts)
}

func (s *sdkLBClient) WaitForReady(ctx context.Context, name string, timeout time.Duration) (*lbtypes.Loadbalancer, error) {
	ready, err := s.client.LoadBalancers().WaitForReady(ctx, name, timeout)
	if err == nil {
		return ready, nil
	}
	// The waiter only reports that it timed out.
	if current, getErr := s.client.LoadBalancers().Get(ctx, name); getErr != nil {
		return nil, fmt.Errorf("%w: %w", err, getErr)
	} else if reason := lbNotReadyReason(current); reason != "" {
		return nil, fmt.Errorf("%w: %s", err, reason)
	}
	return nil, err
}

func (s *sdkLBClient) Delete(ctx context.Context, lbName string, listenerNames []string) error {
	return lbCleanup(ctx, s.client, lbName, listenerNames, s.owner)
}

func (s *sdkLBClient) GetLB(ctx context.Context, name string) (*lbtypes.Loadbalancer, error) {
	r, err := s.client.LoadBalancers().Get(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := s.owner.check(name, resourceLabels(r.Metadata.UserLabels)); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *sdkLBClient) HasDependents(ctx context.Context, name string) (bool, error) {
	return lbHasDependents(ctx, s.client, name, s.owner)
}

func (s *sdkLBClient) SharedAttachments(ctx context.Context, lbName string) ([]string, error) {
	return lbSharedAttachments(ctx, s.client, lbName)
}

// GetLoadBalancer returns the load balancer status for the given service.
func (lb *loadBalancer) GetLoadBalancer(ctx context.Context, clusterName string, service *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	lbName := lb.GetLoadBalancerName(ctx, clusterName, service)
	lb.logger.Debug("getting load balancer", "name", lbName, "service", service.Name)

	evrocLB, err := lb.lb.GetLB(ctx, lbName)
	if err != nil {
		if isNotFound(err) {
			// The service controller skips cleanup and removes its finalizer when
			// exists is false. A missing frontend must not hide a partial stack.
			exists, err := lb.hasManagedDependents(ctx, lbName, service)
			return &v1.LoadBalancerStatus{}, exists, err
		}
		return nil, false, fmt.Errorf("failed to get load balancer %q: %w", lbName, err)
	}

	return toLBStatus(evrocLB, service, lb.frontendIPv6(service)), true, nil
}

// GetLoadBalancerName returns the name of the load balancer for the given service.
func (lb *loadBalancer) GetLoadBalancerName(_ context.Context, clusterName string, service *v1.Service) string {
	identity := clusterName + "/" + string(service.UID)
	if service.UID == "" {
		// Services received from Kubernetes always have a UID. The fallback keeps
		// tests and pre-persistence callers deterministic without reintroducing
		// namespace/name collisions between clusters.
		identity += "/" + service.Namespace + "/" + service.Name
	}
	sum := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%s%x", managedLBPrefix, sum[:12])
}

// EnsureLoadBalancer creates or updates a load balancer for the given service.
func (lb *loadBalancer) EnsureLoadBalancer(ctx context.Context, clusterName string, service *v1.Service, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	lbName := lb.GetLoadBalancerName(ctx, clusterName, service)
	lb.logger.Info("ensuring load balancer", "name", lbName, "service", service.Name, "nodes", len(nodes))

	if err := validateService(service, lb.config.LoadBalancers.StackType); err != nil {
		lb.logger.Error("service is not supported", "name", lbName, "service", service.Name, "err", err)
		return nil, err
	}

	evrocLB, err := lb.ensureLoadBalancer(ctx, lbName, service, nodes)
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile load balancer: %w", err)
	}

	return toLBStatus(evrocLB, service, lb.frontendIPv6(service)), nil
}

// UpdateLoadBalancer updates the backends of an existing load balancer.
func (lb *loadBalancer) UpdateLoadBalancer(ctx context.Context, clusterName string, service *v1.Service, nodes []*v1.Node) error {
	lbName := lb.GetLoadBalancerName(ctx, clusterName, service)
	lb.logger.Info("updating load balancer", "name", lbName, "nodes", len(nodes))

	if err := validateService(service, lb.config.LoadBalancers.StackType); err != nil {
		return err
	}

	if _, err := lb.ensureLoadBalancer(ctx, lbName, service, nodes); err != nil {
		return fmt.Errorf("failed to update load balancer: %w", err)
	}
	return nil
}

// EnsureLoadBalancerDeleted tears down the full LB resource stack and the managed PublicIP.
func (lb *loadBalancer) EnsureLoadBalancerDeleted(ctx context.Context, clusterName string, service *v1.Service) error {
	lbName := lb.GetLoadBalancerName(ctx, clusterName, service)
	lb.logger.Info("deleting load balancer", "name", lbName, "service", service.Name)

	if err := lb.lb.Delete(ctx, lbName, serviceListenerNames(service)); err != nil {
		return fmt.Errorf("failed to delete load balancer %q: %w", lbName, err)
	}

	// The CCM deletes only the IP it allocated for this service, and never
	// an IP the annotation names:
	//   - annotation names another IP: delete the allocated one, which may
	//     exist from before the annotation was added and would otherwise leak.
	//   - annotation names the allocated IP: keep it. The user has claimed it
	//     to keep the address after the service is gone.
	ipName := lb.publicIPName(lbName)
	if retainsManagedIP(service, ipName) {
		lb.logger.Info("keeping managed public IP claimed by annotation", "name", ipName)
	} else if err := lb.deleteManagedIP(ctx, ipName); err != nil && !isNotFound(err) {
		return fmt.Errorf("failed to delete public IP %q: %w", ipName, err)
	}

	// Cloud deletes are asynchronous. Keep the Service finalizer until the
	// entire stack is absent, and let the service controller retry meanwhile.
	if _, exists, err := lb.GetLoadBalancer(ctx, clusterName, service); err != nil {
		return fmt.Errorf("failed to verify load balancer deletion: %w", err)
	} else if exists {
		return fmt.Errorf("load balancer %q resources are still deleting", lbName)
	}

	lb.logger.Info("load balancer deleted", "name", lbName)
	return nil
}

// checkAttachment rejects switching a Service between a dedicated and a shared
// load balancer, or between two shared ones, since that changes its address.
func (lb *loadBalancer) checkAttachment(ctx context.Context, lbName, shared string, dedicated bool) error {
	unsupported := func(reason string) error {
		return &unsupportedServiceError{field: fmt.Sprintf("annotation %s", annotationSharedLoadBalancer), reason: reason}
	}
	if dedicated {
		if shared == "" {
			return nil
		}
		return unsupported(fmt.Sprintf("switching a Service from its dedicated load balancer to shared load balancer %q is not supported; delete and recreate the Service", shared))
	}
	attached, err := lb.lb.SharedAttachments(ctx, lbName)
	if err != nil {
		return err
	}
	for _, name := range attached {
		switch {
		case name == shared:
			continue
		case shared == "":
			return unsupported(fmt.Sprintf("switching a Service from shared load balancer %q to a dedicated load balancer is not supported; delete and recreate the Service", name))
		default:
			return unsupported(fmt.Sprintf("switching a Service from shared load balancer %q to shared load balancer %q is not supported; delete and recreate the Service", name, shared))
		}
	}
	return nil
}

func (lb *loadBalancer) hasManagedDependents(ctx context.Context, name string, service *v1.Service) (bool, error) {
	if exists, err := lb.lb.HasDependents(ctx, name); err != nil || exists {
		return exists, err
	}
	// Only inspect the deterministic managed IP, never an annotated external IP.
	ipName := lb.publicIPName(name)
	if retainsManagedIP(service, ipName) {
		return false, nil
	}
	ip, err := lb.ips.Get(ctx, ipName)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check managed public IP: %w", err)
	}
	return true, lb.checkManagedIP(ip)
}

func (lb *loadBalancer) ensureLoadBalancer(ctx context.Context, lbName string, service *v1.Service, nodes []*v1.Node) (*lbtypes.Loadbalancer, error) {
	// A Service on a shared load balancer uses that load balancer's address and
	// gets no dedicated load balancer or public IP.
	shared := sharedLoadBalancerName(service)
	readyName := lbName
	var publicIPRef string
	if shared != "" {
		// The load balancer client only reaches this CCM's project and region,
		// so a reference elsewhere would silently select a namesake here.
		if project, region, _, _ := sharedLoadBalancerRef(service); (project != "" && project != lb.config.Context.Project) || (region != "" && region != lb.config.Context.Region) {
			return nil, &unsupportedServiceError{
				field:  fmt.Sprintf("annotation %s", annotationSharedLoadBalancer),
				reason: fmt.Sprintf("the load balancer must be in project %q, region %q", lb.config.Context.Project, lb.config.Context.Region),
			}
		}
		readyName = shared
	}
	existing, err := lb.lb.GetLB(ctx, lbName)
	if isNotFound(err) {
		existing = nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to check existing load balancer: %w", err)
	}
	if err := lb.checkAttachment(ctx, lbName, shared, existing != nil); err != nil {
		return nil, err
	}
	internal := wantsInternal(service)
	if shared == "" {
		if internal && lb.config.LoadBalancers.BackendNetwork == nil {
			return nil, &unsupportedServiceError{
				field: fmt.Sprintf("annotation %s=%s", annotationLBType, lbTypeInternal),
				reason: "an internal load balancer takes its private addresses from the configured network, " +
					"so loadbalancers.backendNetwork must be set in the CCM configuration",
			}
		}

		// Check immutable fields before allocating a public IP or updating backends.
		if existing != nil {
			if err := lbCheckScheme(lbName, existing, internal); err != nil {
				return nil, err
			}
			network := lb.backendNetwork()
			if internal {
				if err := lbCheckNetworks(lbName, existing, network, lb.frontendNetwork()); err != nil {
					return nil, err
				}
			} else if drift := lbNetworkDrift(existing, network, nil); len(drift) > 0 {
				// Blocking updates here would leave stale nodes in the backend pool.
				lb.logger.Warn("load balancer network differs from loadbalancers.backendNetwork and cannot be changed",
					"name", lbName, "differs", drift)
			}
		}

		if internal {
			if existing == nil {
				if err := lb.preflightInternal(ctx, lb.frontendIPv6(service)); err != nil {
					return nil, err
				}
			}
		} else if publicIPRef, err = lb.ensurePublicIP(ctx, lbName, service); err != nil {
			return nil, err
		}
	}

	listeners := make([]listenerInput, 0, len(service.Spec.Ports))
	for _, port := range service.Spec.Ports {
		listeners = append(listeners, listenerInput{
			Name:         listenerName(port),
			FrontendPort: port.Port,
			BackendPort:  port.NodePort,
		})
	}

	hcPort, hcPath := healthCheck(service)
	_, err = lb.lb.Ensure(ctx, lbEnsureOptions{
		Name:                            lbName,
		PublicIPRef:                     publicIPRef,
		Listeners:                       listeners,
		BackendRefs:                     lb.nodeVMRefs(nodes),
		ProxyProtocol:                   wantsProxyProtocol(service),
		HealthCheckPort:                 hcPort,
		HealthCheckDisableProxyProtocol: service.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyLocal,
		HealthCheckPath:                 hcPath,
		HealthCheckHost:                 service.Annotations[annotationHealthCheckHost],
		TLSHostnames:                    tlsHostnames(service),
		SharedLoadBalancer:              shared,
		BackendStackType:                lb.config.LoadBalancers.StackType,
		BackendNetwork:                  lb.backendNetwork(),
		FrontendNetwork:                 lb.frontendNetwork(),
		Internal:                        internal,
	})
	if err != nil {
		return nil, err
	}

	// Kubernetes may persist an empty status if we return before the address is ready.
	evrocLB, err := lb.lb.WaitForReady(ctx, readyName, loadBalancerWaitTimeout)
	if err != nil {
		return nil, fmt.Errorf("load balancer %q did not become ready: %w", readyName, err)
	}
	if evrocLB == nil {
		return nil, fmt.Errorf("load balancer %q became ready without a resource", readyName)
	}
	// Ready can precede address assignment in some zones.
	if internal {
		if err := lb.checkInternalAddresses(lbName, evrocLB, lb.frontendIPv6(service)); err != nil {
			return nil, err
		}
	}

	lb.logger.Info("load balancer reconciled", "name", lbName)
	return evrocLB, nil
}

// annotatedPublicIPName returns the name of the PublicIP named by the
// public-ip-ref annotation, or "" when the annotation is absent or empty.
func annotatedPublicIPName(service *v1.Service) string {
	ref := strings.TrimSpace(service.Annotations[annotationPublicIPRef])
	if ref == "" {
		return ""
	}
	return path.Base(strings.TrimSuffix(ref, "/"))
}

// retainsManagedIP reports whether the service's public-ip-ref annotation
// names its own managed IP. Deletion then leaves that IP in place, so a
// replacement service can reuse the address through the same annotation.
func retainsManagedIP(service *v1.Service, managedIPName string) bool {
	return annotatedPublicIPName(service) == managedIPName
}

// ensurePublicIP ensures the selected PublicIP exists and returns its ref.
func (lb *loadBalancer) ensurePublicIP(ctx context.Context, lbName string, service *v1.Service) (string, error) {
	if ref := strings.TrimSpace(service.Annotations[annotationPublicIPRef]); ref != "" {
		ipName := annotatedPublicIPName(service)
		if ipName == "." || ipName == "/" || ipName == "" {
			return "", fmt.Errorf("invalid annotated public IP ref %q", ref)
		}
		if _, err := lb.ips.Get(ctx, ipName); err != nil {
			return "", fmt.Errorf("failed to get annotated public IP %q: %w", ipName, err)
		}
		lb.logger.Info("using annotated public IP", "ref", ref)
		return ref, nil
	}

	ipName := lb.publicIPName(lbName)

	// Reuse the IP if it is already there. Creating a load balancer is not
	// atomic, so an earlier attempt may have allocated the IP and then failed
	// on a later step. Treating that as an error would wedge the service
	// permanently: every retry would fail with AlreadyExists and the load
	// balancer would never be created.
	existing, err := lb.ips.Get(ctx, ipName)
	if err == nil {
		if err := lb.checkManagedIP(existing); err != nil {
			return "", err
		}
		lb.logger.Info("reusing public IP from an earlier attempt", "name", ipName)
	} else if isNotFound(err) {
		lb.logger.Info("allocating public IP", "name", ipName)

		// The SDK builder supplies the request's required API metadata.
		if _, err := lb.ips.Create(ctx, newPublicIPRequest(ipName, resourceOwner(lb.config.CCMIdentifier()))); err != nil && !errors.Is(err, evroc.ErrConflict) {
			return "", fmt.Errorf("failed to create public IP: %w", err)
		}
	} else {
		return "", fmt.Errorf("failed to get public IP %q: %w", ipName, err)
	}

	ip, err := lb.ips.WaitForReady(ctx, ipName, publicIPWaitTimeout)
	if err != nil {
		return "", fmt.Errorf("public IP %q did not become ready: %w", ipName, err)
	}
	if ip == nil || ip.Ref() == "" {
		return "", fmt.Errorf("public IP %q became ready without a resource reference", ipName)
	}

	if err := lb.checkManagedIP(ip); err != nil {
		return "", err
	}
	return string(ip.Ref()), nil
}

func (lb *loadBalancer) publicIPName(lbName string) string {
	return fmt.Sprintf("%s-ip", lbName)
}

// listenerName derives a load balancer listener name from a service port.
//
// The port's name is optional: a single-port service usually has none, and
// "%s-%d" would then produce "-80", which the API rejects for not being a
// valid DNS label. The port number alone is unique within a service, so it is
// used when there is no name to qualify it with.
func listenerName(port v1.ServicePort) string {
	if port.Name == "" {
		return fmt.Sprintf("port-%d", port.Port)
	}
	return fmt.Sprintf("%s-%d", port.Name, port.Port)
}

// serviceListenerNames returns the listener name for each of the service's
// ports. Teardown uses these to reconstruct the backend service and route
// names deterministically, so it can clean up even a load balancer that was
// only partially created.
func serviceListenerNames(service *v1.Service) []string {
	names := make([]string, 0, len(service.Spec.Ports))
	for _, port := range service.Spec.Ports {
		names = append(names, listenerName(port))
	}
	return names
}

func (lb *loadBalancer) frontendNetwork() *lbtypes.LoadbalancerSpecFrontendNetwork {
	front := lb.config.LoadBalancers.FrontendNetwork
	if front == nil {
		return lbFrontendNetwork(lb.backendNetwork())
	}
	refs := make(map[string]string, len(front))
	for zone, id := range front {
		refs[zone] = lb.config.SubnetRef(id)
	}
	return lbFrontendNetwork(lbBackendNetwork(lb.config.VPCRef(), refs))
}

// A nil network lets the platform choose the backend subnets.
func (lb *loadBalancer) backendNetwork() *lbtypes.LoadbalancerSpecBackendNetwork {
	configured := lb.config.LoadBalancers.BackendNetwork
	if configured == nil {
		return nil
	}

	subnets := make(map[string]string, len(configured.Subnets))
	for _, subnet := range configured.Subnets {
		subnets[subnet.Zone] = lb.config.SubnetRef(subnet.SubnetID)
	}
	return lbBackendNetwork(lb.config.VPCRef(), subnets)
}

// nodeVMRefs converts Kubernetes nodes to fully-qualified VM refs.
func (lb *loadBalancer) nodeVMRefs(nodes []*v1.Node) []string {
	refs := make([]string, 0, len(nodes))
	for _, node := range nodes {
		ref := fmt.Sprintf("/compute/projects/%s/regions/%s/virtualMachines/%s",
			lb.config.Context.Project, lb.config.Context.Region, node.Name)
		refs = append(refs, ref)
	}
	return refs
}

// toLBStatus reports the service's ingress once the load balancer has a
// frontend address. A service on its own load balancer reports that address.
// A service on a shared load balancer is reached by server name only, so it
// reports its TLS hostnames instead. This also keeps kube-proxy from routing
// the shared address straight to one of the services sharing it.
// Wildcard hostnames are left out, since Kubernetes rejects them in status.
func toLBStatus(evrocLB *lbtypes.Loadbalancer, service *v1.Service, ipv6Only bool) *v1.LoadBalancerStatus {
	status := &v1.LoadBalancerStatus{}
	if lbIsInternal(evrocLB) {
		status.Ingress = internalIngress(evrocLB, ipv6Only)
		return status
	}
	if evrocLB.Status.Networking == nil || evrocLB.Status.Networking.PublicIPv4Address == nil {
		return status
	}
	address := *evrocLB.Status.Networking.PublicIPv4Address
	if address == "" {
		return status
	}
	if sharedLoadBalancerName(service) == "" {
		status.Ingress = []v1.LoadBalancerIngress{{IP: address}}
		return status
	}
	for _, hostname := range tlsHostnames(service) {
		if !strings.HasPrefix(hostname, "*.") {
			status.Ingress = append(status.Ingress, v1.LoadBalancerIngress{Hostname: hostname})
		}
	}
	return status
}

// Public IPs are IPv4 even when the nodes only have IPv6 addresses.
func newPublicIPRequest(name string, owner resourceOwner) *networkingtypes.PublicIPRequest {
	return networking.NewPublicIPBuilder(name).WithLabels(owner.labels()).Build()
}

func (lb *loadBalancer) checkManagedIP(ip *networkingtypes.PublicIP) error {
	if ip == nil {
		return fmt.Errorf("managed public IP lookup returned no resource")
	}
	return resourceOwner(lb.config.CCMIdentifier()).check(ip.Metadata.Id, resourceLabels(ip.Metadata.UserLabels))
}

func (lb *loadBalancer) deleteManagedIP(ctx context.Context, name string) error {
	ip, err := lb.ips.Get(ctx, name)
	if err != nil {
		return err
	}
	if err := lb.checkManagedIP(ip); err != nil {
		return err
	}
	return lb.ips.Delete(ctx, name)
}

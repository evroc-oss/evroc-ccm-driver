// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	lbtypes "github.com/evroc-oss/evroc-go-sdk/types/loadbalancer"
	networkingtypes "github.com/evroc-oss/evroc-go-sdk/types/networking"
	v1 "k8s.io/api/core/v1"

	ccmconfig "github.com/evroc-oss/evroc-ccm-driver/pkg/config"
)

type subnetService interface {
	Get(ctx context.Context, name string) (*networkingtypes.Subnet, error)
}

// The VPC and frontend subnets must belong to the CCM project and region.
func (lb *loadBalancer) preflightInternal(ctx context.Context, ipv6 bool) error {
	network := lb.config.LoadBalancers.BackendNetwork
	project, region := lb.config.Context.Project, lb.config.Context.Region

	if _, err := refInScope(lb.config.VPCRef(), "virtualPrivateClouds", project, region); err != nil {
		return fmt.Errorf("loadbalancers.backendNetwork.vpcID: %w", err)
	}

	subnets := slices.Clone(network.Subnets)
	slices.SortFunc(subnets, func(a, b ccmconfig.LoadBalancerBackendSubnetConfig) int { return strings.Compare(a.Zone, b.Zone) })
	for _, configured := range subnets {
		id := configured.SubnetID
		if front := lb.config.LoadBalancers.FrontendNetwork; front != nil {
			id = front[configured.Zone]
		}
		name, err := refInScope(lb.config.SubnetRef(id), "subnets", project, region)
		if err != nil {
			return fmt.Errorf("internal frontend subnet for zone %q: %w", configured.Zone, err)
		}
		subnet, err := lb.subnets.Get(ctx, name)
		if isAccessDenied(err) {
			// The kubernetesCCMAgent role can attach to subnets but not read them.
			lb.logger.Info("cannot read subnet, skipping its IP family check", "subnet", name, "zone", configured.Zone)
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to look up subnet %q for zone %q: %w", name, configured.Zone, err)
		}
		// Every subnet has IPv6, but only dual-stack subnets have IPv4.
		if !ipv6 && subnet.Spec.StackType == networkingtypes.SubnetSpecStackTypeIpv6Only {
			return fmt.Errorf("subnet %q for zone %q is IPv6-only, but the Service requires IPv4", name, configured.Zone)
		}
	}
	return nil
}

func refInScope(ref, collection, project, region string) (string, error) {
	parts := strings.Split(ref, "/")
	if len(parts) != 8 || parts[0] != "" || parts[1] != "networking" || parts[2] != "projects" ||
		parts[4] != "regions" || parts[6] != collection || parts[7] == "" {
		return "", fmt.Errorf("%q is not a fully-qualified %s reference", ref, collection)
	}
	if parts[3] != project || parts[5] != region {
		return "", fmt.Errorf("%q is outside the CCM's project %q and region %q, but an internal load balancer's "+
			"network must be in the same project and region", ref, project, region)
	}
	return parts[7], nil
}

// On dual-stack clusters an IPv6 Service still uses IPv4 backends.
func (lb *loadBalancer) frontendIPv6(service *v1.Service) bool {
	stack := lb.config.LoadBalancers.StackType
	return stack == ccmconfig.StackTypeIPv6Only || (stack == ccmconfig.StackTypeDualStack && slices.Equal(service.Spec.IPFamilies, []v1.IPFamily{v1.IPv6Protocol}))
}

func internalAddresses(evrocLB *lbtypes.Loadbalancer, ipv6Only bool) map[string]string {
	addresses := map[string]string{}
	if evrocLB == nil || evrocLB.Status.Networking == nil || evrocLB.Status.Networking.ZonalAddresses == nil {
		return addresses
	}
	for _, zonal := range *evrocLB.Status.Networking.ZonalAddresses {
		address := zonal.PrivateIPv4Address
		if ipv6Only {
			address = zonal.Ipv6Address
		}
		if address != nil && *address != "" {
			addresses[zonal.Zone] = *address
		}
	}
	return addresses
}

func (lb *loadBalancer) checkInternalAddresses(lbName string, evrocLB *lbtypes.Loadbalancer, ipv6 bool) error {
	addresses := internalAddresses(evrocLB, ipv6)
	var missing []string
	for _, subnet := range lb.config.LoadBalancers.BackendNetwork.Subnets {
		if addresses[subnet.Zone] == "" {
			missing = append(missing, subnet.Zone)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	family := "private IPv4"
	if ipv6 {
		family = "IPv6"
	}
	return fmt.Errorf("internal load balancer %q has no %s address yet in zone(s) %s",
		lbName, family, strings.Join(missing, ", "))
}

// internalIngress orders addresses by zone to keep Service status stable.
func internalIngress(evrocLB *lbtypes.Loadbalancer, ipv6Only bool) []v1.LoadBalancerIngress {
	addresses := internalAddresses(evrocLB, ipv6Only)
	zones := make([]string, 0, len(addresses))
	for zone := range addresses {
		zones = append(zones, zone)
	}
	slices.Sort(zones)

	ingress := make([]v1.LoadBalancerIngress, 0, len(zones))
	for _, zone := range zones {
		ingress = append(ingress, v1.LoadBalancerIngress{IP: addresses[zone]})
	}
	return ingress
}

type networkView struct {
	vpc     string
	subnets map[string]string // zone to subnet
}

func normalizeRef(ref string) string {
	if i := strings.Index(ref, "/projects/"); i >= 0 {
		return ref[i:]
	}
	return ref
}

func backendView(network *lbtypes.LoadbalancerSpecBackendNetwork) *networkView {
	if network == nil {
		return nil
	}
	view := &networkView{vpc: normalizeRef(network.VpcRef), subnets: map[string]string{}}
	for _, subnet := range network.Subnets {
		view.subnets[subnet.Zone] = normalizeRef(subnet.SubnetRef)
	}
	return view
}

func frontendView(network *lbtypes.LoadbalancerSpecFrontendNetwork) *networkView {
	if network == nil {
		return nil
	}
	view := &networkView{vpc: normalizeRef(network.VpcRef), subnets: map[string]string{}}
	for _, subnet := range network.Subnets {
		view.subnets[subnet.Zone] = normalizeRef(subnet.SubnetRef)
	}
	return view
}

func sameNetwork(a, b *networkView) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.vpc == b.vpc && maps.Equal(a.subnets, b.subnets)
}

func lbNetworkDrift(existing *lbtypes.Loadbalancer, configured *lbtypes.LoadbalancerSpecBackendNetwork, frontend *lbtypes.LoadbalancerSpecFrontendNetwork) []string {
	if configured == nil {
		return nil
	}
	var drift []string
	if !sameNetwork(backendView(existing.Spec.BackendNetwork), backendView(configured)) {
		drift = append(drift, "backend network")
	}
	if frontend != nil && !sameNetwork(frontendView(existing.Spec.FrontendNetwork), frontendView(frontend)) {
		drift = append(drift, "frontend network")
	}
	return drift
}

func lbCheckNetworks(name string, existing *lbtypes.Loadbalancer, configured *lbtypes.LoadbalancerSpecBackendNetwork, frontend *lbtypes.LoadbalancerSpecFrontendNetwork) error {
	drift := lbNetworkDrift(existing, configured, frontend)
	if len(drift) == 0 {
		return nil
	}
	return fmt.Errorf("internal load balancer %q has a different %s than configured; "+
		"networks cannot be changed, so restore the configuration or delete the Service and create it again",
		name, strings.Join(drift, " and "))
}

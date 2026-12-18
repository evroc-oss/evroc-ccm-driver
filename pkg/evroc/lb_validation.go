// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	ccmconfig "github.com/evroc-oss/evroc-ccm-driver/pkg/config"
)

const (
	// annotationLBType defaults to external and is immutable after creation.
	annotationLBType = "ccm.evroc.com/lb-type"

	// annotationProxyProtocol enables PROXY protocol on the backend services.
	annotationProxyProtocol = "ccm.evroc.com/proxy-protocol"

	// annotationHealthCheckPort names a Service port (by name or number) whose
	// node port the load balancer health checks instead of each traffic port.
	annotationHealthCheckPort = "ccm.evroc.com/health-check-port"

	// annotationHealthCheckPath switches the health check from TCP to an HTTP
	// GET of this path.
	annotationHealthCheckPath = "ccm.evroc.com/health-check-path"

	// annotationHealthCheckHost overrides the HTTP probe Host header.
	annotationHealthCheckHost = "ccm.evroc.com/health-check-host"

	// annotationTLSHostnames is a comma-separated list of hostnames. When set,
	// every port becomes a TLS passthrough listener that only accepts
	// connections whose server name (SNI) matches one of them.
	annotationTLSHostnames = "ccm.evroc.com/tls-hostnames"

	// annotationSharedLoadBalancer names an existing load balancer to attach
	// the service to instead of creating one. The service's TLS routes are
	// added to that load balancer's TLS listeners, matched by port, so several
	// services can share one address and be told apart by server name.
	annotationSharedLoadBalancer = "ccm.evroc.com/shared-load-balancer"

	lbTypeExternal = "external"
	lbTypeInternal = "internal"
)

// unsupportedServiceError describes a Service this provider cannot implement
// faithfully. It is returned rather than approximated, so that a service never
// appears healthy while silently behaving differently from what it asked for.
type unsupportedServiceError struct {
	field  string
	reason string
}

func (e *unsupportedServiceError) Error() string {
	return fmt.Sprintf("%s is not supported by the evroc load balancer: %s", e.field, e.reason)
}

// validateService rejects services requesting behaviour the evroc load
// balancer cannot provide.
func validateService(service *v1.Service, stackType string) error {
	if err := validatePorts(service); err != nil {
		return err
	}
	if err := validateLBType(service); err != nil {
		return err
	}
	if err := validateTrafficPolicy(service); err != nil {
		return err
	}
	if err := validateHealthCheck(service); err != nil {
		return err
	}
	if err := validateSessionAffinity(service); err != nil {
		return err
	}
	if err := validateTLSHostnames(service); err != nil {
		return err
	}
	if wantsInternal(service) && sharedLoadBalancerName(service) != "" {
		return &unsupportedServiceError{field: annotationLBType, reason: "internal load balancers cannot use a shared public frontend"}
	}
	if err := validateSharedLoadBalancer(service); err != nil {
		return err
	}
	return validateIPFamilies(service, stackType)
}

func validatePorts(service *v1.Service) error {
	for _, port := range service.Spec.Ports {
		// Protocol is defaulted to TCP by the Kubernetes API. Accept the empty
		// value as TCP as well so validation remains useful for objects built by
		// clients before API defaulting has run.
		if port.Protocol != "" && port.Protocol != v1.ProtocolTCP {
			return &unsupportedServiceError{
				field:  fmt.Sprintf("spec.ports[%q].protocol: %s", port.Name, port.Protocol),
				reason: "the evroc load balancer API currently supports TCP listeners only",
			}
		}
		if port.NodePort == 0 {
			return &unsupportedServiceError{
				field:  fmt.Sprintf("spec.ports[%q].nodePort: 0", port.Name),
				reason: "evroc load balancers forward to node ports; enable load balancer node-port allocation",
			}
		}
	}
	return nil
}

func wantsInternal(service *v1.Service) bool {
	return service.Annotations[annotationLBType] == lbTypeInternal
}

func validateLBType(service *v1.Service) error {
	switch t := service.Annotations[annotationLBType]; t {
	case "", lbTypeExternal:
		return nil
	case lbTypeInternal:
		if strings.TrimSpace(service.Annotations[annotationPublicIPRef]) != "" {
			return &unsupportedServiceError{
				field:  fmt.Sprintf("annotation %s=%s", annotationLBType, lbTypeInternal),
				reason: fmt.Sprintf("an internal load balancer has no public IP, so the %s annotation cannot be used with it", annotationPublicIPRef),
			}
		}
		return nil
	default:
		return &unsupportedServiceError{
			field:  fmt.Sprintf("annotation %s=%s", annotationLBType, t),
			reason: fmt.Sprintf("must be %q or %q", lbTypeExternal, lbTypeInternal),
		}
	}
}

// validateTrafficPolicy checks that externalTrafficPolicy: Local can be
// honoured.
//
// Under Local, kube-proxy only forwards to pods on the same node, so the load
// balancer must health check kube-proxy's healthCheckNodePort to avoid sending
// traffic to nodes that would drop it. Kubernetes allocates that port together
// with the node ports; without it the service cannot be routed correctly.
//
// Note that Local does not preserve the client source address on evroc, since
// the load balancer is a proxy. Backends that need the client address must
// opt in to the PROXY protocol.
func validateTrafficPolicy(service *v1.Service) error {
	if service.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyLocal && service.Spec.HealthCheckNodePort == 0 {
		return &unsupportedServiceError{
			field:  "spec.healthCheckNodePort: 0",
			reason: "externalTrafficPolicy: Local requires a health check node port; enable load balancer node-port allocation",
		}
	}
	return nil
}

// validateHealthCheck checks the health check annotations. Under
// externalTrafficPolicy: Local the check must stay on kube-proxy's
// healthCheckNodePort, or nodes without a local pod would keep receiving
// traffic, so the annotations are rejected there rather than ignored.
func validateHealthCheck(service *v1.Service) error {
	port, path := service.Annotations[annotationHealthCheckPort], service.Annotations[annotationHealthCheckPath]
	host := service.Annotations[annotationHealthCheckHost]
	if port == "" && path == "" && host == "" {
		return nil
	}
	if service.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyLocal {
		return &unsupportedServiceError{
			field:  fmt.Sprintf("annotation %s", annotationHealthCheckPort),
			reason: "externalTrafficPolicy: Local always health checks spec.healthCheckNodePort",
		}
	}
	if host != "" && path == "" {
		return &unsupportedServiceError{
			field:  fmt.Sprintf("annotation %s", annotationHealthCheckHost),
			reason: "requires ccm.evroc.com/health-check-path for an HTTP health check",
		}
	}
	// Health-check hosts must follow the DNS1123 subdomain format (max 253
	// characters), without a scheme or port.
	if host != "" && len(validation.IsDNS1123Subdomain(host)) != 0 {
		return &unsupportedServiceError{
			field:  fmt.Sprintf("annotation %s=%s", annotationHealthCheckHost, host),
			reason: "must be a lowercase hostname or IPv4 address without a scheme or port",
		}
	}
	if port != "" && findServicePort(service, port) == nil {
		return &unsupportedServiceError{
			field:  fmt.Sprintf("annotation %s=%s", annotationHealthCheckPort, port),
			reason: "must be the name or number of a port in spec.ports",
		}
	}
	if path != "" && !strings.HasPrefix(path, "/") {
		return &unsupportedServiceError{
			field:  fmt.Sprintf("annotation %s=%s", annotationHealthCheckPath, path),
			reason: "must be an absolute path",
		}
	}
	return nil
}

// findServicePort returns the Service port matching the given name or number.
func findServicePort(service *v1.Service, nameOrNumber string) *v1.ServicePort {
	for i := range service.Spec.Ports {
		p := &service.Spec.Ports[i]
		if p.Name == nameOrNumber || strconv.Itoa(int(p.Port)) == nameOrNumber {
			return p
		}
	}
	return nil
}

// healthCheck returns the node port and HTTP path the load balancer must
// health check, or 0 and "" for a TCP check of each traffic port. Under
// externalTrafficPolicy: Local this is kube-proxy's healthCheckNodePort;
// otherwise it comes from the health check annotations.
func healthCheck(service *v1.Service) (port int32, path string) {
	if service.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyLocal {
		return service.Spec.HealthCheckNodePort, localHealthCheckPath
	}
	if p := findServicePort(service, service.Annotations[annotationHealthCheckPort]); p != nil {
		port = p.NodePort
	}
	return port, service.Annotations[annotationHealthCheckPath]
}

func validateSessionAffinity(service *v1.Service) error {
	if service.Spec.SessionAffinity == v1.ServiceAffinityClientIP {
		return &unsupportedServiceError{
			field:  "spec.sessionAffinity: ClientIP",
			reason: "the evroc load balancer backend services have no session affinity setting",
		}
	}
	return nil
}

// External load balancers require a public IPv4 address.
func validateIPFamilies(service *v1.Service, stackType string) error {
	supported, reason := v1.IPv4Protocol, "evroc load balancer frontends support IPv4 only"
	if wantsInternal(service) {
		reason = "internal load balancers require a single IP family supported by the cluster"
		if stackType == ccmconfig.StackTypeDualStack && len(service.Spec.IPFamilies) == 1 && service.Spec.IPFamilies[0] == v1.IPv6Protocol {
			return nil
		}
		if stackType == ccmconfig.StackTypeIPv6Only {
			supported = v1.IPv6Protocol
			reason = "loadbalancers.stackType is ipv6-only, so internal load balancers support IPv6 only"
		}
	}
	for _, family := range service.Spec.IPFamilies {
		if family != supported {
			return &unsupportedServiceError{
				field:  fmt.Sprintf("spec.ipFamilies: %v", service.Spec.IPFamilies),
				reason: reason,
			}
		}
	}
	return nil
}

// wantsProxyProtocol reports whether the service opted in to the PROXY
// protocol. It defaults to off: enabling it prepends a header that a backend
// which cannot parse it will read as application data, breaking every
// connection, so it is never turned on implicitly.
func wantsProxyProtocol(service *v1.Service) bool {
	return service.Annotations[annotationProxyProtocol] == "true"
}

// tlsHostnames returns the hostnames of the TLS hostnames annotation, or nil
// when the service did not ask for TLS passthrough listeners.
func tlsHostnames(service *v1.Service) []string {
	value, ok := service.Annotations[annotationTLSHostnames]
	if !ok {
		return nil
	}
	var hostnames []string
	for _, hostname := range strings.Split(value, ",") {
		hostnames = append(hostnames, strings.TrimSpace(hostname))
	}
	return hostnames
}

// validateTLSHostnames checks the TLS hostnames annotation. Each entry is a
// DNS name, optionally with a leading "*." wildcard. An empty or malformed
// list is rejected rather than falling back to TCP listeners, which would
// accept connections for any server name.
func validateTLSHostnames(service *v1.Service) error {
	for _, hostname := range tlsHostnames(service) {
		if len(validation.IsDNS1123Subdomain(strings.TrimPrefix(hostname, "*."))) > 0 {
			return &unsupportedServiceError{
				field:  fmt.Sprintf("annotation %s=%s", annotationTLSHostnames, service.Annotations[annotationTLSHostnames]),
				reason: fmt.Sprintf("%q is not a DNS hostname with an optional leading *. wildcard", hostname),
			}
		}
	}
	return nil
}

// loadBalancerRefRe matches a fully qualified load balancer reference and
// captures its project, region and name.
var loadBalancerRefRe = regexp.MustCompile(`^/loadbalancer/projects/([^/]+)/regions/([^/]+)/loadBalancers/([^/]+)$`)

// sharedLoadBalancerRef splits the shared load balancer annotation into the
// project, region and name it refers to. A bare name has no project or region.
// ok is false when the value is neither a name nor a fully qualified
// load balancer reference.
func sharedLoadBalancerRef(service *v1.Service) (project, region, name string, ok bool) {
	value := strings.TrimSpace(service.Annotations[annotationSharedLoadBalancer])
	if strings.HasPrefix(value, "/") {
		m := loadBalancerRefRe.FindStringSubmatch(value)
		if m == nil {
			return "", "", "", false
		}
		project, region, name = m[1], m[2], m[3]
	} else {
		name = value
	}
	return project, region, name, len(validation.IsDNS1123Label(name)) == 0
}

// sharedLoadBalancerName returns the name of the load balancer named by the
// shared load balancer annotation, or "" when the service gets a load
// balancer of its own.
func sharedLoadBalancerName(service *v1.Service) string {
	if _, ok := service.Annotations[annotationSharedLoadBalancer]; !ok {
		return ""
	}
	_, _, name, _ := sharedLoadBalancerRef(service)
	return name
}

// validateSharedLoadBalancer checks the shared load balancer annotation. A
// shared listener can only tell services apart by server name, so the service
// must be exposed through TLS hostnames, and the address is the shared load
// balancer's, so a public IP cannot be chosen.
func validateSharedLoadBalancer(service *v1.Service) error {
	value, ok := service.Annotations[annotationSharedLoadBalancer]
	if !ok {
		return nil
	}
	field := fmt.Sprintf("annotation %s=%s", annotationSharedLoadBalancer, value)
	if _, _, _, ok := sharedLoadBalancerRef(service); !ok {
		return &unsupportedServiceError{
			field:  field,
			reason: "must be a load balancer name or a reference of the form /loadbalancer/projects/<project>/regions/<region>/loadBalancers/<name>",
		}
	}
	hostnames := tlsHostnames(service)
	if len(hostnames) == 0 {
		return &unsupportedServiceError{field: field, reason: "requires " + annotationTLSHostnames}
	}
	// Kubernetes requires concrete hostnames in Service ingress status.
	for _, hostname := range hostnames {
		if strings.HasPrefix(hostname, "*.") {
			return &unsupportedServiceError{field: field, reason: "does not support wildcard TLS hostnames"}
		}
	}
	if _, ok := service.Annotations[annotationPublicIPRef]; ok {
		return &unsupportedServiceError{field: field, reason: "cannot be combined with " + annotationPublicIPRef}
	}
	return nil
}

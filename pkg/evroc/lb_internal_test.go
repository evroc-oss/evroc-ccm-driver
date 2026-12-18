// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	evroc "github.com/evroc-oss/evroc-go-sdk"
	lbtypes "github.com/evroc-oss/evroc-go-sdk/types/loadbalancer"
	networkingtypes "github.com/evroc-oss/evroc-go-sdk/types/networking"
	v1 "k8s.io/api/core/v1"

	ccmconfig "github.com/evroc-oss/evroc-ccm-driver/pkg/config"
)

const (
	testVPCRef     = "/networking/projects/test-project/regions/se-sto/virtualPrivateClouds/vpc"
	testSubnetARef = "/networking/projects/test-project/regions/se-sto/subnets/sub-a"
	testSubnetBRef = "/networking/projects/test-project/regions/se-sto/subnets/sub-b"
)

func internalTestConfig() *ccmconfig.Config {
	cfg := testLBConfig()
	cfg.LoadBalancers.BackendNetwork = &ccmconfig.LoadBalancerBackendNetworkConfig{
		VPCID: "vpc",
		Subnets: []ccmconfig.LoadBalancerBackendSubnetConfig{
			{Zone: "b", SubnetID: "sub-b"},
			{Zone: "a", SubnetID: "sub-a"},
		},
	}
	return cfg
}

func internalService() *v1.Service {
	service := testService("api", "default")
	service.Annotations = map[string]string{annotationLBType: lbTypeInternal}
	return service
}

// testLB accepts comma-separated addresses per zone. An empty value simulates a pending address.
func testLB(t *testing.T, scheme string, zones map[string]string) *lbtypes.Loadbalancer {
	t.Helper()
	spec := map[string]any{}
	if scheme != "" {
		spec["scheme"] = scheme
	}
	status := map[string]any{}
	if zones != nil {
		var zonal []map[string]any
		for zone, address := range zones {
			entry := map[string]any{"zone": zone}
			for _, ip := range strings.Split(address, ",") {
				switch {
				case strings.Contains(ip, ":"):
					entry["ipv6Address"] = ip
				case ip != "":
					entry["privateIPv4Address"] = ip
				}
			}
			zonal = append(zonal, entry)
		}
		status["networking"] = map[string]any{"zonalAddresses": zonal}
	}
	if scheme == "Internal" {
		spec["backendNetwork"], spec["frontendNetwork"] = testNetwork(testVPCRef, testSubnetARef, testSubnetBRef), testNetwork(testVPCRef, testSubnetARef, testSubnetBRef)
	}
	data, err := json.Marshal(map[string]any{"metadata": map[string]any{"id": "lb"}, "spec": spec, "status": status})
	if err != nil {
		t.Fatal(err)
	}
	lb := &lbtypes.Loadbalancer{}
	if err := json.Unmarshal(data, lb); err != nil {
		t.Fatal(err)
	}
	return lb
}

type fakeSubnets struct {
	err        error
	stackTypes map[string]networkingtypes.SubnetSpecStackType
	gets       []string
}

func (f *fakeSubnets) Get(_ context.Context, name string) (*networkingtypes.Subnet, error) {
	f.gets = append(f.gets, name)
	if f.err != nil {
		return nil, f.err
	}
	stackType, ok := f.stackTypes[name]
	if !ok {
		return nil, evroc.ErrNotFound
	}
	subnet := &networkingtypes.Subnet{}
	subnet.Spec.StackType = stackType
	return subnet, nil
}

func dualStackSubnets() *fakeSubnets {
	return &fakeSubnets{stackTypes: map[string]networkingtypes.SubnetSpecStackType{
		"sub-a": networkingtypes.SubnetSpecStackTypeDualStack,
		"sub-b": networkingtypes.SubnetSpecStackTypeDualStack,
	}}
}

func newInternalTestLB(client lbClient, ips publicIPService, subnets subnetService) *loadBalancer {
	lb := newTestLB(client, ips)
	lb.config = internalTestConfig()
	lb.subnets = subnets
	return lb
}

func completeLB(t *testing.T) *lbtypes.Loadbalancer {
	return testLB(t, "Internal", map[string]string{"b": "10.0.1.5", "a": "10.0.0.5"})
}

func TestEnsureLoadBalancer_Internal_CreatesWithoutPublicIP(t *testing.T) {
	client := &recordingLBClient{waitResult: completeLB(t)}
	ips := &recordingPublicIPs{}
	lb := newInternalTestLB(client, ips, dualStackSubnets())

	status, err := lb.EnsureLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a"))
	if err != nil {
		t.Fatal(err)
	}
	if ips.created || len(ips.getNames) != 0 {
		t.Errorf("internal load balancer touched public IPs: created=%v gets=%v", ips.created, ips.getNames)
	}
	if len(client.ensured) != 1 || !client.ensured[0].Internal || client.ensured[0].PublicIPRef != "" {
		t.Fatalf("ensure options = %+v, want one internal request without a public IP", client.ensured)
	}
	var got []string
	for _, ingress := range status.Ingress {
		got = append(got, ingress.IP)
	}
	if fmt.Sprint(got) != "[10.0.0.5 10.0.1.5]" {
		t.Errorf("ingress = %v, want the zone a address then the zone b address", got)
	}
}

func TestEnsureLoadBalancer_Internal_RequiresNetworkConfig(t *testing.T) {
	client := &recordingLBClient{}
	ips := &recordingPublicIPs{}
	lb := newInternalTestLB(client, ips, dualStackSubnets())
	lb.config = testLBConfig()

	_, err := lb.EnsureLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a"))
	if err == nil || !strings.Contains(err.Error(), "loadbalancers.backendNetwork must be set") {
		t.Fatalf("error = %v, want the missing network configuration", err)
	}
	if len(client.ensured) != 0 || ips.created {
		t.Error("something was created without a configured network")
	}
}

func TestEnsureLoadBalancer_SchemeMismatch_MutatesNothing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing *lbtypes.Loadbalancer
		service  *v1.Service
		want     string
	}{
		{name: "internal service, external load balancer", existing: testLB(t, "", nil), service: internalService(), want: "is External but the Service asks for Internal"},
		{name: "internal service, explicit external", existing: testLB(t, "External", nil), service: internalService(), want: "is External but the Service asks for Internal"},
		{name: "external service, internal load balancer", existing: completeLB(t), service: testService("api", "default"), want: "is Internal but the Service asks for External"},
	} {
		for _, entry := range []string{"EnsureLoadBalancer", "UpdateLoadBalancer"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				client := &recordingLBClient{existing: tc.existing}
				ips := &recordingPublicIPs{ip: testPublicIP("ip", "203.0.113.7")}
				lb := newInternalTestLB(client, ips, dualStackSubnets())

				var err error
				if entry == "EnsureLoadBalancer" {
					_, err = lb.EnsureLoadBalancer(context.Background(), "cluster", tc.service, testNodes("node-a"))
				} else {
					err = lb.UpdateLoadBalancer(context.Background(), "cluster", tc.service, testNodes("node-a"))
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %v, want %q", err, tc.want)
				}
				if len(client.ensured) != 0 || ips.created || ips.deleted || len(ips.getNames) != 0 {
					t.Errorf("mismatch mutated or looked up resources: ensured=%d created=%v deleted=%v gets=%v",
						len(client.ensured), ips.created, ips.deleted, ips.getNames)
				}
			})
		}
	}
}

func TestEnsureLoadBalancer_Internal_ExistingInternalIsUpdated(t *testing.T) {
	client := &recordingLBClient{existing: completeLB(t), waitResult: completeLB(t)}
	subnets := dualStackSubnets()
	lb := newInternalTestLB(client, &recordingPublicIPs{}, subnets)

	if err := lb.UpdateLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a")); err != nil {
		t.Fatal(err)
	}
	if len(client.ensured) != 1 {
		t.Fatalf("ensure calls = %d, want 1", len(client.ensured))
	}
	if len(subnets.gets) != 0 {
		t.Errorf("subnets looked up for an existing load balancer: %v", subnets.gets)
	}
}

func TestEnsureLoadBalancer_Internal_RequiresAnAddressInEveryZone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ready *lbtypes.Loadbalancer
		want  string
	}{
		{name: "no addresses", ready: testLB(t, "Internal", nil), want: "zone(s) a, b"},
		{name: "one zone missing", ready: testLB(t, "Internal", map[string]string{"a": "10.0.0.5"}), want: "zone(s) b"},
		{name: "zone listed without an address", ready: testLB(t, "Internal", map[string]string{"a": "10.0.0.5", "b": ""}), want: "zone(s) b"},
		// The count matches, but the zones differ.
		{name: "right count, wrong zones", ready: testLB(t, "Internal", map[string]string{"a": "10.0.0.5", "z": "10.0.9.5"}), want: "zone(s) b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingLBClient{waitResult: tc.ready}
			lb := newInternalTestLB(client, &recordingPublicIPs{}, dualStackSubnets())

			status, err := lb.EnsureLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one naming %q", err, tc.want)
			}
			if status != nil {
				t.Errorf("a partial status was published: %v", status)
			}
		})
	}
}

func TestInternalLBStatus(t *testing.T) {
	address := "203.0.113.7"
	external := &lbtypes.Loadbalancer{}
	external.Status.Networking = &lbtypes.LoadbalancerStatusNetworking{PublicIPv4Address: &address}

	publicOnInternal := testLB(t, "Internal", nil)
	publicOnInternal.Status.Networking = &lbtypes.LoadbalancerStatusNetworking{PublicIPv4Address: &address}

	for _, tc := range []struct {
		name     string
		lb       *lbtypes.Loadbalancer
		ipv6Only bool
		want     []string
	}{
		{name: "dual-stack addresses publish IPv4", lb: testLB(t, "Internal", map[string]string{"a": "10.0.0.5,fd00::5"}), want: []string{"10.0.0.5"}},
		{name: "ipv6-only cluster publishes IPv6", lb: testLB(t, "Internal", map[string]string{"b": "fd00:1::5", "a": "10.0.0.5,fd00::5"}), ipv6Only: true, want: []string{"fd00::5", "fd00:1::5"}},
		{name: "ipv6-only cluster never publishes IPv4", lb: testLB(t, "Internal", map[string]string{"a": "10.0.0.5"}), ipv6Only: true},
		{name: "external publishes the public address", lb: external, want: []string{"203.0.113.7"}},
		{name: "internal is ordered by zone", lb: testLB(t, "Internal", map[string]string{"c": "10.0.2.5", "a": "10.0.0.5", "b": "10.0.1.5"}), want: []string{"10.0.0.5", "10.0.1.5", "10.0.2.5"}},
		{name: "internal skips zones without an address", lb: testLB(t, "Internal", map[string]string{"a": "10.0.0.5", "b": ""}), want: []string{"10.0.0.5"}},
		{name: "internal with no addresses publishes nothing", lb: testLB(t, "Internal", nil)},
		{name: "internal never falls back to a public address", lb: publicOnInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, ingress := range toLBStatus(tc.lb, internalService(), tc.ipv6Only).Ingress {
				got = append(got, ingress.IP)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("ingress = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEnsureLoadBalancer_Internal_Preflight(t *testing.T) {
	ipv6Only := dualStackSubnets()
	ipv6Only.stackTypes["sub-b"] = networkingtypes.SubnetSpecStackTypeIpv6Only

	for _, tc := range []struct {
		name    string
		subnets *fakeSubnets
		mutate  func(*ccmconfig.Config)
		want    string
	}{
		{name: "ipv6-only subnet", subnets: ipv6Only, want: `subnet "sub-b" for zone "b" is IPv6-only`},
		{name: "unknown subnet", subnets: &fakeSubnets{stackTypes: map[string]networkingtypes.SubnetSpecStackType{}}, want: "failed to look up subnet"},
		{
			name: "subnet in another project", subnets: dualStackSubnets(),
			mutate: func(c *ccmconfig.Config) {
				c.LoadBalancers.BackendNetwork.Subnets[0].SubnetID = "/networking/projects/other/regions/se-sto/subnets/sub-b"
			},
			want: `outside the CCM's project "test-project"`,
		},
		{
			name: "subnet in another region", subnets: dualStackSubnets(),
			mutate: func(c *ccmconfig.Config) {
				c.LoadBalancers.BackendNetwork.Subnets[0].SubnetID = "/networking/projects/test-project/regions/other/subnets/sub-b"
			},
			want: `outside the CCM's project "test-project" and region "se-sto"`,
		},
		{
			name: "vpc in another project", subnets: dualStackSubnets(),
			mutate: func(c *ccmconfig.Config) {
				c.LoadBalancers.BackendNetwork.VPCID = "/networking/projects/other/regions/se-sto/virtualPrivateClouds/vpc"
			},
			want: "loadbalancers.backendNetwork.vpcID",
		},
		{
			name: "malformed subnet ref", subnets: dualStackSubnets(),
			mutate: func(c *ccmconfig.Config) {
				c.LoadBalancers.BackendNetwork.Subnets[0].SubnetID = "/networking/projects/test-project/regions/se-sto/virtualPrivateClouds/sub-b"
			},
			want: "is not a fully-qualified subnets reference",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingLBClient{waitResult: completeLB(t)}
			ips := &recordingPublicIPs{}
			lb := newInternalTestLB(client, ips, tc.subnets)
			if tc.mutate != nil {
				tc.mutate(lb.config)
			}

			_, err := lb.EnsureLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if len(client.ensured) != 0 || ips.created {
				t.Error("resources were created for a network that cannot work")
			}
		})
	}
}

// The kubernetesCCMAgent role cannot read subnets, and the API hides that behind a gateway 404.
func TestEnsureLoadBalancer_Internal_WithoutSubnetReadAccess(t *testing.T) {
	for _, denied := range []error{
		&evroc.APIError{StatusCode: http.StatusNotFound, Reason: "Not Found"},
		evroc.ErrForbidden,
	} {
		client := &recordingLBClient{waitResult: completeLB(t)}
		lb := newInternalTestLB(client, &recordingPublicIPs{}, &fakeSubnets{err: denied})
		if _, err := lb.EnsureLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a")); err != nil {
			t.Errorf("%v: EnsureLoadBalancer() error = %v", denied, err)
		}
		if len(client.ensured) != 1 {
			t.Errorf("%v: load balancer was not created", denied)
		}
	}
}

func TestEnsureLoadBalancer_Internal_IPv6Only(t *testing.T) {
	ipv6Subnets := dualStackSubnets()
	for name := range ipv6Subnets.stackTypes {
		ipv6Subnets.stackTypes[name] = networkingtypes.SubnetSpecStackTypeIpv6Only
	}
	complete := map[string]string{"a": "fd00::5", "b": "fd00:1::5"}

	for _, tc := range []struct {
		name    string
		subnets *fakeSubnets
		zones   map[string]string
		wantErr string
	}{
		{name: "ipv6-only subnets", subnets: ipv6Subnets, zones: complete},
		{name: "dual-stack subnets", subnets: dualStackSubnets(), zones: map[string]string{"a": "10.0.0.5,fd00::5", "b": "10.0.1.5,fd00:1::5"}},
		{name: "one zone without IPv6", subnets: ipv6Subnets, zones: map[string]string{"a": "fd00::5", "b": "10.0.1.5"}, wantErr: "no IPv6 address yet in zone(s) b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingLBClient{waitResult: testLB(t, "Internal", tc.zones)}
			ips := &recordingPublicIPs{}
			lb := newInternalTestLB(client, ips, tc.subnets)
			lb.config.LoadBalancers.StackType = ccmconfig.StackTypeIPv6Only
			service := internalService()
			service.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}

			status, err := lb.EnsureLoadBalancer(context.Background(), "cluster", service, testNodes("node-a"))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ips.created || len(client.ensured) != 1 || client.ensured[0].BackendStackType != ccmconfig.StackTypeIPv6Only {
				t.Fatalf("created public IP=%v ensured=%+v, want IPv6 backends and no public IP", ips.created, client.ensured)
			}
			var got []string
			for _, ingress := range status.Ingress {
				got = append(got, ingress.IP)
			}
			if fmt.Sprint(got) != "[fd00::5 fd00:1::5]" {
				t.Errorf("ingress = %v, want the IPv6 addresses in zone order", got)
			}
		})
	}
}

func TestValidateService_IPFamilies(t *testing.T) {
	ipv4, ipv6 := v1.IPv4Protocol, v1.IPv6Protocol
	for _, tc := range []struct {
		name      string
		internal  bool
		stackType string
		families  []v1.IPFamily
		wantErr   string
	}{
		{name: "internal IPv6 on an ipv6-only cluster", internal: true, stackType: ccmconfig.StackTypeIPv6Only, families: []v1.IPFamily{ipv6}},
		{name: "internal IPv4 on an ipv6-only cluster", internal: true, stackType: ccmconfig.StackTypeIPv6Only, families: []v1.IPFamily{ipv4}, wantErr: "support IPv6 only"},
		{name: "internal IPv6 on a dual-stack cluster", internal: true, stackType: ccmconfig.StackTypeDualStack, families: []v1.IPFamily{ipv6}},
		{name: "internal dual-stack Service", internal: true, stackType: ccmconfig.StackTypeDualStack, families: []v1.IPFamily{ipv4, ipv6}, wantErr: "single IP family"},
		{name: "external IPv6 on an ipv6-only cluster", stackType: ccmconfig.StackTypeIPv6Only, families: []v1.IPFamily{ipv6}, wantErr: "support IPv4 only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := testService("api", "default")
			if tc.internal {
				service = internalService()
			}
			service.Spec.IPFamilies = tc.families

			err := validateService(service, tc.stackType)
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestEnsureLoadBalancer_External_IgnoresInternalChecks(t *testing.T) {
	client := &recordingLBClient{address: "203.0.113.7"}
	ips := &recordingPublicIPs{ip: testPublicIP("ip", "203.0.113.7")}
	subnets := &fakeSubnets{}
	lb := newInternalTestLB(client, ips, subnets)
	lb.config.LoadBalancers.BackendNetwork.VPCID = "/networking/projects/other/regions/se-sto/virtualPrivateClouds/vpc"

	status, err := lb.EnsureLoadBalancer(context.Background(), "cluster", testService("api", "default"), testNodes("node-a"))
	if err != nil {
		t.Fatal(err)
	}
	if len(subnets.gets) != 0 || len(client.ensured) != 1 || client.ensured[0].Internal {
		t.Errorf("external service took the internal path: subnets=%v ensured=%+v", subnets.gets, client.ensured)
	}
	if len(status.Ingress) != 1 || status.Ingress[0].IP != "203.0.113.7" {
		t.Errorf("ingress = %v, want the public address", status.Ingress)
	}
}

func TestLBFrontendNetwork(t *testing.T) {
	if lbFrontendNetwork(nil) != nil {
		t.Fatal("no backend network must give no frontend network")
	}
	backend := &lbtypes.LoadbalancerSpecBackendNetwork{VpcRef: testVPCRef}
	frontend := lbFrontendNetwork(backend)
	if frontend.VpcRef != testVPCRef {
		t.Errorf("vpcRef = %q, want %q", frontend.VpcRef, testVPCRef)
	}
}

func TestEnsureLoadBalancerDeleted_IsSchemeAgnostic(t *testing.T) {
	for _, tc := range []struct {
		name        string
		service     *v1.Service
		ip          *networkingtypes.PublicIP
		wantDeleted bool
		wantErr     string
	}{
		{name: "internal service with a leftover managed IP", service: internalService(), ip: testPublicIP("ip", "203.0.113.7"), wantDeleted: true},
		{name: "external service", service: testService("api", "default"), ip: testPublicIP("ip", "203.0.113.7"), wantDeleted: true},
		{
			name:    "internal service, retained managed IP",
			service: serviceWithAnnotations(internalService(), map[string]string{annotationPublicIPRef: "$MANAGED"}),
			ip:      testPublicIP("ip", "203.0.113.7"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingLBClient{}
			ips := &recordingPublicIPs{ip: tc.ip}
			lb := newInternalTestLB(client, ips, dualStackSubnets())
			service := tc.service
			if service.Annotations[annotationPublicIPRef] == "$MANAGED" {
				service.Annotations[annotationPublicIPRef] = lb.publicIPName(lb.GetLoadBalancerName(context.Background(), "cluster", service))
			}

			err := lb.EnsureLoadBalancerDeleted(context.Background(), "cluster", service)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("error = %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if ips.deleted != tc.wantDeleted {
				t.Errorf("public IP deleted = %v, want %v", ips.deleted, tc.wantDeleted)
			}
		})
	}
}

// An ownership error keeps the finalizer until the name conflict is resolved.
func TestEnsureLoadBalancerDeleted_ForeignIPIsNeverDeleted(t *testing.T) {
	for _, service := range []*v1.Service{internalService(), testService("api", "default")} {
		foreign := testPublicIP("ip", "203.0.113.7")
		foreign.Metadata.UserLabels = nil

		client := &recordingLBClient{}
		ips := &recordingPublicIPs{ip: foreign}
		lb := newInternalTestLB(client, ips, dualStackSubnets())

		err := lb.EnsureLoadBalancerDeleted(context.Background(), "cluster", service)
		if err == nil {
			t.Fatal("deletion succeeded over a public IP this CCM does not own")
		}
		if errors.Is(err, evroc.ErrNotFound) {
			t.Fatalf("error = %v, want an ownership error", err)
		}
		if ips.deleted {
			t.Error("a public IP this CCM does not own was deleted")
		}
	}
}

func serviceWithAnnotations(service *v1.Service, annotations map[string]string) *v1.Service {
	for k, v := range annotations {
		service.Annotations[k] = v
	}
	return service
}

func internalEnsureOptions(lbName string, internal bool) lbEnsureOptions {
	return lbEnsureOptions{
		Owner:          "test-project",
		Name:           lbName,
		PublicIPRef:    "/networking/projects/test-project/regions/se-sto/publicIPs/ip",
		Listeners:      []listenerInput{{Name: "http-80", FrontendPort: 80, BackendPort: 30080}},
		BackendRefs:    []string{"/compute/projects/test-project/regions/se-sto/virtualMachines/node-a"},
		BackendNetwork: lbBackendNetwork(testVPCRef, map[string]string{"a": testSubnetARef, "b": testSubnetBRef}),
		Internal:       internal,
	}
}

func newEnsureRecorder(lbName string, conflict bool, scheme string) *sdkRecorder {
	return &sdkRecorder{
		conflict: conflict, lbName: lbName, listener: "http-80", lbScheme: scheme,
		posts: map[string]map[string]any{}, patches: map[string]map[string]any{}, deletes: map[string]bool{},
	}
}

func lbRequest(requests map[string]map[string]any) map[string]any {
	for path, body := range requests {
		if strings.HasSuffix(path, "/loadBalancers") || strings.HasSuffix(path, "/loadBalancers/ccm-0123456789abcdef01234567") {
			return body["spec"].(map[string]any)
		}
	}
	return nil
}

func TestLBEnsure_Create(t *testing.T) {
	const lbName = "ccm-0123456789abcdef01234567"

	t.Run("internal has a scheme and frontend network but no public IP", func(t *testing.T) {
		r := newEnsureRecorder(lbName, false, "")
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, r), internalEnsureOptions(lbName, true)); err != nil {
			t.Fatal(err)
		}
		spec := lbRequest(r.posts)
		if spec == nil {
			t.Fatal("no load balancer was created")
		}
		if _, ok := spec["publicIPRef"]; ok {
			t.Errorf("internal load balancer was sent a public IP: %v", spec)
		}
		if spec["scheme"] != "Internal" {
			t.Errorf("scheme = %v, want Internal", spec["scheme"])
		}
		backend, frontend := spec["backendNetwork"], spec["frontendNetwork"]
		if frontend == nil || fmt.Sprint(frontend) != fmt.Sprint(backend) {
			t.Errorf("frontendNetwork = %v, want the same as backendNetwork %v", frontend, backend)
		}
	})

	t.Run("internal keeps IPv6 frontend subnets separate from backend subnets", func(t *testing.T) {
		r := newEnsureRecorder(lbName, false, "")
		opts := internalEnsureOptions(lbName, true)
		opts.BackendStackType = ccmconfig.StackTypeDualStack
		opts.FrontendNetwork = lbFrontendNetwork(lbBackendNetwork(testVPCRef, map[string]string{
			"a": "/networking/projects/test-project/regions/se-sto/subnets/vip-a",
			"b": "/networking/projects/test-project/regions/se-sto/subnets/vip-b",
		}))
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, r), opts); err != nil {
			t.Fatal(err)
		}
		spec := lbRequest(r.posts)
		data, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		var created lbtypes.Loadbalancer
		if err := json.Unmarshal(data, &created.Spec); err != nil {
			t.Fatal(err)
		}
		if err := lbCheckNetworks(lbName, &created, opts.BackendNetwork, opts.FrontendNetwork); err != nil {
			t.Fatalf("unexpected create request %s: %v", data, err)
		}
	})

	t.Run("external is unchanged", func(t *testing.T) {
		r := newEnsureRecorder(lbName, false, "")
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, r), internalEnsureOptions(lbName, false)); err != nil {
			t.Fatal(err)
		}
		spec := lbRequest(r.posts)
		if spec["publicIPRef"] == nil || spec["scheme"] != nil || spec["frontendNetwork"] != nil {
			t.Errorf("external request = %v, want a public IP and no scheme or frontend network", spec)
		}
	})
}

func TestLBEnsure_CreateConflict(t *testing.T) {
	const lbName = "ccm-0123456789abcdef01234567"

	t.Run("existing internal is patched without a public IP", func(t *testing.T) {
		r := newEnsureRecorder(lbName, true, "Internal")
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, r), internalEnsureOptions(lbName, true)); err != nil {
			t.Fatal(err)
		}
		spec := lbRequest(r.patches)
		if spec == nil {
			t.Fatal("the load balancer was not patched")
		}
		for _, field := range []string{"publicIPRef", "scheme", "frontendNetwork", "backendNetwork"} {
			if _, ok := spec[field]; ok {
				t.Errorf("patch sent immutable or unwanted field %q: %v", field, spec)
			}
		}
		if spec["listeners"] == nil {
			t.Errorf("patch has no listeners: %v", spec)
		}
	})

	t.Run("existing external is patched with its public IP", func(t *testing.T) {
		r := newEnsureRecorder(lbName, true, "")
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, r), internalEnsureOptions(lbName, false)); err != nil {
			t.Fatal(err)
		}
		if spec := lbRequest(r.patches); spec["publicIPRef"] == nil {
			t.Errorf("patch = %v, want the public IP", spec)
		}
	})

	for _, tc := range []struct {
		name     string
		internal bool
		existing string
		want     string
	}{
		{name: "internal wanted, external exists", internal: true, existing: "", want: "is External but the Service asks for Internal"},
		{name: "external wanted, internal exists", internal: false, existing: "Internal", want: "is Internal but the Service asks for External"},
	} {
		t.Run(tc.name+" patches nothing", func(t *testing.T) {
			r := newEnsureRecorder(lbName, true, tc.existing)
			_, err := lbEnsure(context.Background(), testSDKLBClient(t, r), internalEnsureOptions(lbName, tc.internal))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			// Backend resources may already have been patched.
			if spec := lbRequest(r.patches); spec != nil {
				t.Errorf("a mismatched load balancer was patched: %v", spec)
			}
		})
	}
}

// Reverse the zone order to catch positional comparisons.
func testNetwork(vpc, subnetA, subnetB string) map[string]any {
	return map[string]any{"vpcRef": vpc, "subnets": []any{
		map[string]any{"zone": "b", "subnetRef": subnetB},
		map[string]any{"zone": "a", "subnetRef": subnetA},
	}}
}

func TestLBNetworkDrift(t *testing.T) {
	configured := lbBackendNetwork(testVPCRef, map[string]string{"a": testSubnetARef, "b": testSubnetBRef})
	otherSubnet := "/networking/projects/test-project/regions/se-sto/subnets/other"

	withNetworks := func(backend, frontend map[string]any) *lbtypes.Loadbalancer {
		lb := testLB(t, "Internal", nil)
		data, err := json.Marshal(map[string]any{"spec": map[string]any{"backendNetwork": backend, "frontendNetwork": frontend}})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, lb); err != nil {
			t.Fatal(err)
		}
		return lb
	}
	same := testNetwork(testVPCRef, testSubnetARef, testSubnetBRef)
	changed := testNetwork(testVPCRef, testSubnetARef, otherSubnet)
	otherVPC := testNetwork("/networking/projects/test-project/regions/se-sto/virtualPrivateClouds/other", testSubnetARef, testSubnetBRef)
	versioned := testNetwork("/networking/v1alpha1"+testVPCRef, "/networking/v1alpha1"+testSubnetARef, "/networking/v1alpha1"+testSubnetBRef)

	for _, tc := range []struct {
		name     string
		existing *lbtypes.Loadbalancer
		internal bool
		want     string
	}{
		{name: "same networks in another order", existing: withNetworks(same, same), internal: true},
		{name: "same refs qualified with an API version", existing: withNetworks(versioned, versioned), internal: true},
		{name: "changed backend subnet", existing: withNetworks(changed, same), internal: true, want: "backend network"},
		{name: "changed frontend subnet", existing: withNetworks(same, changed), internal: true, want: "frontend network"},
		{name: "changed VPC", existing: withNetworks(otherVPC, otherVPC), internal: true, want: "backend network and frontend network"},
		{name: "no network recorded", existing: testLB(t, "", nil), internal: true, want: "backend network and frontend network"},
		{name: "external checks only the backend network", existing: withNetworks(same, changed), internal: false},
		{name: "external with a changed backend network", existing: withNetworks(changed, nil), internal: false, want: "backend network"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var front *lbtypes.LoadbalancerSpecFrontendNetwork
			if tc.internal {
				front = lbFrontendNetwork(configured)
			}
			got := strings.Join(lbNetworkDrift(tc.existing, configured, front), " and ")
			if got != tc.want {
				t.Errorf("drift = %q, want %q", got, tc.want)
			}
		})
	}

	if drift := lbNetworkDrift(testLB(t, "", nil), nil, nil); drift != nil {
		t.Errorf("drift = %v with no network configured, want none", drift)
	}
}

func TestEnsureLoadBalancer_Internal_NetworkDrift_MutatesNothing(t *testing.T) {
	existing := testLB(t, "Internal", nil)
	changed := testNetwork(testVPCRef, testSubnetARef, "/networking/projects/test-project/regions/se-sto/subnets/other")
	data, _ := json.Marshal(map[string]any{"spec": map[string]any{"backendNetwork": changed, "frontendNetwork": changed}})
	if err := json.Unmarshal(data, existing); err != nil {
		t.Fatal(err)
	}

	for _, entry := range []string{"EnsureLoadBalancer", "UpdateLoadBalancer"} {
		t.Run(entry, func(t *testing.T) {
			client := &recordingLBClient{existing: existing}
			ips := &recordingPublicIPs{}
			lb := newInternalTestLB(client, ips, dualStackSubnets())

			var err error
			if entry == "EnsureLoadBalancer" {
				_, err = lb.EnsureLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a"))
			} else {
				err = lb.UpdateLoadBalancer(context.Background(), "cluster", internalService(), testNodes("node-a"))
			}
			if err == nil || !strings.Contains(err.Error(), "different backend network and frontend network") {
				t.Fatalf("error = %v, want a network drift error", err)
			}
			if len(client.ensured) != 0 || ips.created {
				t.Error("a load balancer on another network was reconciled")
			}
		})
	}
}

func TestEnsureLoadBalancer_External_NetworkDriftIsNotAnError(t *testing.T) {
	existing := testLB(t, "", nil)
	client := &recordingLBClient{existing: existing, address: "203.0.113.7"}
	lb := newInternalTestLB(client, &recordingPublicIPs{ip: testPublicIP("ip", "203.0.113.7")}, dualStackSubnets())

	if err := lb.UpdateLoadBalancer(context.Background(), "cluster", testService("api", "default"), testNodes("node-a")); err != nil {
		t.Fatalf("error = %v, want the external load balancer to keep being updated", err)
	}
	if len(client.ensured) != 1 {
		t.Errorf("ensure calls = %d, want 1", len(client.ensured))
	}
}

func TestLBEnsure_CreateConflict_NetworkDrift(t *testing.T) {
	const lbName = "ccm-0123456789abcdef01234567"
	r := newEnsureRecorder(lbName, true, "Internal")
	r.lbSubnetB = "/networking/projects/test-project/regions/se-sto/subnets/other"

	_, err := lbEnsure(context.Background(), testSDKLBClient(t, r), internalEnsureOptions(lbName, true))
	if err == nil || !strings.Contains(err.Error(), "different backend network and frontend network") {
		t.Fatalf("error = %v, want a network drift error", err)
	}
	if spec := lbRequest(r.patches); spec != nil {
		t.Errorf("a load balancer on another network was patched: %v", spec)
	}
}

func TestInternalIPv6SeparateFrontend(t *testing.T) {
	subnets := &fakeSubnets{stackTypes: map[string]networkingtypes.SubnetSpecStackType{"vip-a": networkingtypes.SubnetSpecStackTypeIpv6Only, "vip-b": networkingtypes.SubnetSpecStackTypeIpv6Only}}
	existing := testLB(t, "Internal", map[string]string{"a": "fd00::1", "b": "fd00::2"})
	client := &recordingLBClient{waitResult: existing}
	lb := newInternalTestLB(client, &recordingPublicIPs{}, subnets)
	lb.config.LoadBalancers.StackType = ccmconfig.StackTypeDualStack
	lb.config.LoadBalancers.FrontendNetwork = map[string]string{"a": "vip-a", "b": "vip-b"}
	svc := internalService()
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
	status, err := lb.EnsureLoadBalancer(context.Background(), "cluster", svc, testNodes("node-a"))
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Ingress) != 2 || status.Ingress[0].IP != "fd00::1" || status.Ingress[1].IP != "fd00::2" {
		t.Fatalf("status: %+v", status)
	}
	opts := client.ensured[0]
	if opts.BackendStackType != ccmconfig.StackTypeDualStack || opts.BackendNetwork.Subnets[0].SubnetRef != testSubnetARef || opts.FrontendNetwork.Subnets[0].SubnetRef != lb.config.SubnetRef("vip-a") {
		t.Fatalf("unexpected networks: %+v", opts)
	}
	existing.Spec.FrontendNetwork = opts.FrontendNetwork
	if err := lbCheckNetworks("lb", existing, opts.BackendNetwork, opts.FrontendNetwork); err != nil {
		t.Fatal(err)
	}
}

func TestInternalRejectsSharedFrontend(t *testing.T) {
	svc := internalService()
	svc.Annotations[annotationSharedLoadBalancer] = "shared"
	svc.Annotations[annotationTLSHostnames] = "api.example.com"
	if err := validateService(svc, ccmconfig.StackTypeDualStack); err == nil || !strings.Contains(err.Error(), "shared public frontend") {
		t.Fatalf("expected incompatible frontend error, got %v", err)
	}
}

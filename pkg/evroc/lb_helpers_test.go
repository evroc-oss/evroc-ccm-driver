// SPDX-License-Identifier: Apache-2.0
// Copyright (c) 2026 evroc

package evroc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	evroc "github.com/evroc-oss/evroc-go-sdk"
	sdkconfig "github.com/evroc-oss/evroc-go-sdk/config"
	"github.com/evroc-oss/evroc-go-sdk/loadbalancer"
)

type sdkRecorder struct {
	conflict            bool
	missingLoadBalancer bool
	lbScheme            string
	lbSubnetB           string // overrides the subnet for zone b
	lbName              string
	listener            string
	methods             []string
	posts               map[string]map[string]any
	patches             map[string]map[string]any
	deletes             map[string]bool
}

func (r *sdkRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.methods = append(r.methods, req.Method+" "+req.URL.Path)
	w.Header().Set("Content-Type", "application/json")

	if req.Method == http.MethodPost && r.posts != nil {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.posts[req.URL.Path] = body
	}
	if req.Method == http.MethodPost && r.conflict {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"reason":"already exists"}`))
		return
	}
	if req.Method == http.MethodPatch {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.patches[req.URL.Path] = body
	}
	if req.Method == http.MethodDelete {
		r.deletes[path.Base(req.URL.Path)] = true
		if r.missingLoadBalancer && strings.Contains(req.URL.Path, "/loadBalancers/") {
			writeJSON(w, http.StatusNotFound, map[string]any{"reason": "NotFound"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/l4Routes") {
		items := []any{}
		if r.conflict {
			items = []any{
				map[string]any{"metadata": map[string]any{"id": lbRouteName(r.lbName, r.listener)}},
				map[string]any{"metadata": map[string]any{"id": lbRouteName(r.lbName, "old-90")}},
				map[string]any{"metadata": map[string]any{"id": "another-lb-old-90-route"}},
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/tlsRoutes") {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
		return
	}
	if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/backendServices") {
		items := []any{}
		if r.conflict {
			items = []any{
				map[string]any{"metadata": map[string]any{"id": lbBackendServiceName(r.lbName, r.listener)}},
				map[string]any{"metadata": map[string]any{"id": lbBackendServiceName(r.lbName, "old-90")}},
				map[string]any{"metadata": map[string]any{"id": "another-lb-old-90-svc"}},
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}

	name := path.Base(req.URL.Path)
	switch {
	case strings.Contains(req.URL.Path, "/backendPools"):
		writeJSON(w, successStatus(req.Method), map[string]any{
			"metadata": map[string]any{"id": name, "userLabels": map[string]string{managedByLabel: "test-project"}},
			"spec":     map[string]any{},
		})
	case strings.Contains(req.URL.Path, "/backendServices"):
		writeJSON(w, successStatus(req.Method), map[string]any{
			"metadata": map[string]any{"id": name, "userLabels": map[string]string{managedByLabel: "test-project"}},
			"spec":     map[string]any{"port": 30080},
		})
	case strings.Contains(req.URL.Path, "/l4Routes"):
		writeJSON(w, successStatus(req.Method), map[string]any{
			"metadata": map[string]any{"id": name, "userLabels": map[string]string{managedByLabel: "test-project"}},
			"spec":     map[string]any{"backendServiceRef": "ref"},
		})
	case strings.Contains(req.URL.Path, "/tlsRoutes"):
		writeJSON(w, successStatus(req.Method), map[string]any{
			"metadata": map[string]any{"id": name, "userLabels": map[string]string{managedByLabel: "test-project"}},
			"spec":     map[string]any{"backendServiceRef": "ref", "hostnames": []string{"app.example.com"}},
		})
	case strings.Contains(req.URL.Path, "/loadBalancers"):
		spec := map[string]any{"publicIPRef": "/networking/projects/p/regions/r/publicIPs/ip"}
		if r.lbScheme != "" {
			spec = map[string]any{"scheme": r.lbScheme}
		}
		if r.lbScheme == "Internal" {
			subnetB := testSubnetBRef
			if r.lbSubnetB != "" {
				subnetB = r.lbSubnetB
			}
			network := map[string]any{"vpcRef": testVPCRef, "subnets": []any{
				map[string]any{"zone": "b", "subnetRef": subnetB},
				map[string]any{"zone": "a", "subnetRef": testSubnetARef},
			}}
			spec["backendNetwork"], spec["frontendNetwork"] = network, network
		}
		writeJSON(w, successStatus(req.Method), map[string]any{
			"metadata": map[string]any{"id": r.lbName, "userLabels": map[string]string{managedByLabel: "test-project"}},
			"spec":     spec,
		})
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"reason": "NotFound"})
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func successStatus(method string) int {
	if method == http.MethodPost {
		return http.StatusCreated
	}
	return http.StatusOK
}

func testSDKLBClient(t *testing.T, recorder http.Handler) *loadbalancer.Client {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) *http.Response {
		response := httptest.NewRecorder()
		recorder.ServeHTTP(response, req)
		return response.Result()
	})}
	client, err := evroc.New(context.Background(), sdkconfig.Config{
		Auth: sdkconfig.AuthConfig{Token: "test-token", ClientID: "test", TokenURL: "https://auth.test/token"},
		API:  sdkconfig.APIConfig{BaseURL: "https://api.test"},
		Context: sdkconfig.ContextConfig{
			Organization: "test-org", Project: "test-project", Region: "se-sto",
		},
	}, evroc.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatalf("create SDK client: %v", err)
	}
	return client.LoadBalancer()
}

type roundTripperFunc func(*http.Request) *http.Response

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req), nil
}

func TestLBEnsureSDKContract(t *testing.T) {
	const lbName, listener = "ccm-0123456789abcdef01234567", "http-80"
	opts := lbEnsureOptions{
		Owner:       "test-project",
		Name:        lbName,
		PublicIPRef: "/networking/projects/p/regions/r/publicIPs/ip",
		Listeners: []listenerInput{
			{
				Name:         listener,
				FrontendPort: 80,
				BackendPort:  30080,
			},
		},
		BackendRefs: []string{"/compute/projects/p/regions/r/virtualMachines/node-a"},
	}

	const base = "/loadbalancer/v1alpha2/projects/test-project/regions/se-sto/"
	const sharedPath = base + "loadBalancers/shared"
	sharedOpts := opts
	sharedOpts.SharedLoadBalancer = "shared"
	sharedOpts.PublicIPRef = ""
	sharedOpts.TLSHostnames = []string{"a.example.com", "b.example.com"}

	t.Run("shared TLS lifecycle", func(t *testing.T) {
		r := &sdkRecorder{
			lbName: lbName, listener: listener,
			posts: map[string]map[string]any{}, patches: map[string]map[string]any{}, deletes: map[string]bool{},
		}
		const other = "/loadbalancer/projects/test-project/regions/se-sto/tlsRoutes/other-route"
		shared := map[string]any{
			"metadata": map[string]any{"id": "shared", "resourceVersion": "42"},
			"spec": map[string]any{"listeners": []any{
				map[string]any{"name": "tls", "port": 80, "protocol": "TLS", "routeRefs": []any{other}},
			}},
		}
		// Serve the patched listeners on subsequent reads, including cleanup discovery.
		client := testSDKLBClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.URL.Path, base+"loadBalancers") {
				r.ServeHTTP(w, req)
				return
			}
			r.methods = append(r.methods, req.Method+" "+req.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method + " " + req.URL.Path {
			case "GET " + base + "loadBalancers":
				writeJSON(w, http.StatusOK, map[string]any{"items": []any{shared}})
			case "GET " + base + "loadBalancers/" + lbName:
				writeJSON(w, http.StatusNotFound, map[string]any{"reason": "NotFound"})
			case "GET " + sharedPath:
				writeJSON(w, http.StatusOK, shared)
			case "PATCH " + sharedPath:
				var patch map[string]map[string]any
				if err := json.NewDecoder(req.Body).Decode(&patch); err != nil {
					t.Fatal(err)
				}
				if patch["metadata"]["resourceVersion"] != "42" || len(patch["spec"]) != 1 {
					t.Fatalf("expected a versioned listener-only patch, got %v", patch)
				}
				shared["spec"] = patch["spec"]
				writeJSON(w, http.StatusOK, shared)
			default:
				t.Fatalf("unexpected load balancer request: %s %s", req.Method, req.URL.Path)
			}
		}))
		route := lbRouteName(lbName, listener)
		checkListener := func(want ...string) {
			t.Helper()
			lb, err := client.LoadBalancers().Get(t.Context(), "shared")
			if err != nil {
				t.Fatal(err)
			}
			if lb.Spec.Listeners == nil || len(*lb.Spec.Listeners) != 1 {
				t.Fatalf("unexpected listeners: %+v", lb.Spec.Listeners)
			}
			l := (*lb.Spec.Listeners)[0]
			if l.Protocol != "TLS" || l.Port != 80 || l.RouteRefs == nil || !slices.Equal(*l.RouteRefs, want) {
				t.Fatalf("listener = %+v, want TLS port 80 with routes %v", l, want)
			}
		}
		o := sharedOpts
		lb, err := lbEnsure(t.Context(), client, o)
		if err != nil || lb.Metadata.Id != "shared" {
			t.Fatalf("expected shared load balancer, got %v, %v", lb, err)
		}
		if got := r.posts[base+"tlsRoutes"]["spec"].(map[string]any); fmt.Sprint(got["hostnames"]) != "[a.example.com b.example.com]" || got["backendServiceRef"] != client.BackendServiceRef(lbBackendServiceName(lbName, listener)) {
			t.Fatalf("unexpected TLS route: %v", got)
		}
		checkListener(other, client.TLSRouteRef(route))
		attached, err := lbSharedAttachments(t.Context(), client, lbName)
		if err != nil || !slices.Equal(attached, []string{"shared"}) {
			t.Fatalf("discovered attachments = %v, %v", attached, err)
		}

		// Existing resources cause create conflicts. Only the TLS route needs new names.
		r.conflict = true
		r.methods = nil
		o.TLSHostnames = []string{"new.example.com"}
		if _, err := lbEnsure(t.Context(), client, o); err != nil {
			t.Fatal(err)
		}
		if got := r.patches[base+"tlsRoutes/"+route]["spec"].(map[string]any)["hostnames"]; fmt.Sprint(got) != "[new.example.com]" {
			t.Fatalf("updated hostnames = %v", got)
		}
		if slices.Contains(r.methods, "PATCH "+sharedPath) {
			t.Error("rewrote shared listener for a hostname-only change")
		}
		checkListener(other, client.TLSRouteRef(route))

		r.methods = nil
		if err := lbCleanup(t.Context(), client, lbName, []string{listener}, o.Owner); err != nil {
			t.Fatal(err)
		}
		checkListener(other)
		detach := slices.Index(r.methods, "PATCH "+sharedPath)
		if detach < 0 || slices.Index(r.methods, "DELETE "+base+"tlsRoutes/"+route) <= detach {
			t.Fatalf("expected detach before TLS route deletion: %v", r.methods)
		}
		if !r.deletes[lbPoolName(lbName)] || !r.deletes[lbBackendServiceName(lbName, listener)] {
			t.Fatalf("missing backend cleanup: %v", r.deletes)
		}
	})

	t.Run("missing shared load balancer", func(t *testing.T) {
		r := &sdkRecorder{posts: map[string]map[string]any{}, patches: map[string]map[string]any{}, deletes: map[string]bool{}}
		client := testSDKLBClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodGet && req.URL.Path == sharedPath {
				w.Header().Set("Content-Type", "application/json")
				writeJSON(w, http.StatusNotFound, map[string]any{"reason": "NotFound"})
				return
			}
			r.ServeHTTP(w, req)
		}))
		lb, err := lbEnsure(t.Context(), client, sharedOpts)
		if lb != nil || !errors.Is(err, evroc.ErrNotFound) || !strings.Contains(err.Error(), `shared load balancer "shared"`) {
			t.Fatalf("expected missing shared load balancer, got %v, %v", lb, err)
		}
		if r.posts[base+"loadBalancers"] != nil || len(r.patches) != 0 {
			t.Fatalf("unexpected fallback or patch: %v", r.methods)
		}
	})

	t.Run("health-check PROXY follows policy on create and update", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			conflict bool
			local    bool
		}{
			{
				name:  "create Local",
				local: true,
			},
			{
				name: "create Cluster",
			},
			{
				name:     "update Local",
				conflict: true,
				local:    true,
			},
			{
				name:     "update Cluster",
				conflict: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := &sdkRecorder{
					conflict: tc.conflict,
					lbName:   lbName,
					listener: listener,
					posts:    map[string]map[string]any{},
					patches:  map[string]map[string]any{},
					deletes:  map[string]bool{},
				}
				o := opts
				o.ProxyProtocol = true
				o.HealthCheckDisableProxyProtocol = tc.local
				if tc.local {
					o.HealthCheckPath = localHealthCheckPath
					o.HealthCheckPort = 31000
				}
				if _, err := lbEnsure(context.Background(), testSDKLBClient(t, r), o); err != nil {
					t.Fatal(err)
				}
				requests := r.posts
				suffix := "/backendServices"
				if tc.conflict {
					requests = r.patches
					suffix = "/backendServices/" + lbBackendServiceName(lbName, listener)
				}
				found := false
				for path, body := range requests {
					if !strings.HasSuffix(path, suffix) {
						continue
					}
					found = true
					spec := body["spec"].(map[string]any)
					hc := spec["healthCheck"].(map[string]any)
					if spec["proxyProtocol"] != true || hc["disableProxyProtocol"] != tc.local {
						t.Fatalf("local=%v patch=%v: unexpected PROXY settings: %v", tc.local, tc.conflict, spec)
					}
					// The API requires ipProtocolSelection on every backend service.
					if spec["ipProtocolSelection"] != "IPv4" {
						t.Fatalf("ipProtocolSelection = %v, want IPv4", spec["ipProtocolSelection"])
					}
					if tc.local {
						httpCheck, ok := hc["http"].(map[string]any)
						if !ok || httpCheck["path"] != localHealthCheckPath || hc["targetPort"] != float64(31000) {
							t.Fatalf("Local check must use HTTP %s on port 31000: %v", localHealthCheckPath, hc)
						}
					} else if tc.conflict {
						for _, key := range []string{"http", "targetPort"} {
							if value, exists := hc[key]; !exists || value != nil {
								t.Fatalf("Cluster patch must clear %s: %v", key, hc)
							}
						}
					} else if hc["http"] != nil || hc["targetPort"] != nil {
						t.Fatalf("Cluster create must not set HTTP or target port overrides: %v", hc)
					}
				}
				if !found {
					t.Fatal("missing backend service request")
				}
			})
		}
	})

	t.Run("creates complete resource graph", func(t *testing.T) {
		recorder := &sdkRecorder{
			lbName:   lbName,
			listener: listener,
			patches:  map[string]map[string]any{},
			deletes:  map[string]bool{},
		}
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, recorder), opts); err != nil {
			t.Fatalf("lbEnsure() error = %v", err)
		}
		if got := countMethod(recorder.methods, http.MethodPost); got != 4 {
			t.Errorf("POST count = %d, want pool + service + route + LB", got)
		}
		if len(recorder.patches) != 0 || len(recorder.deletes) != 0 {
			t.Errorf("new graph unexpectedly patched/deleted resources: patches=%v deletes=%v", recorder.patches, recorder.deletes)
		}
	})

	for _, host := range []string{"", "health.example.com"} {
		for _, conflict := range []bool{false, true} {
			name := "creates HTTP health check with valid Host"
			if conflict {
				name = "updates HTTP health check with valid Host"
			}
			t.Run(name+"/"+host, func(t *testing.T) {
				recorder := &sdkRecorder{
					conflict: conflict,
					lbName:   lbName,
					listener: listener,
					posts:    map[string]map[string]any{},
					patches:  map[string]map[string]any{},
					deletes:  map[string]bool{},
				}
				localOpts := opts
				localOpts.HealthCheckPort = 31000
				localOpts.HealthCheckPath = localHealthCheckPath
				localOpts.HealthCheckHost = host
				if _, err := lbEnsure(context.Background(), testSDKLBClient(t, recorder), localOpts); err != nil {
					t.Fatalf("lbEnsure() error = %v", err)
				}
				requests := recorder.posts
				suffix := "/backendServices"
				if conflict {
					requests = recorder.patches
					suffix = "/backendServices/" + lbBackendServiceName(lbName, listener)
				}
				var hc map[string]any
				for requestPath, body := range requests {
					if strings.HasSuffix(requestPath, suffix) {
						hc, _ = body["spec"].(map[string]any)["healthCheck"].(map[string]any)
					}
				}
				if hc == nil {
					t.Fatalf("backend service health check was not sent: %v", requests)
				}
				if hc["disableProxyProtocol"] != false {
					t.Errorf("Cluster HTTP check must explicitly restore PROXY inheritance: %v", hc)
				}
				httpCheck, _ := hc["http"].(map[string]any)
				if hc["tcp"] != nil || httpCheck["path"] != localHealthCheckPath || hc["targetPort"] != float64(31000) {
					t.Errorf("healthCheck = %v, want HTTP %s on port 31000", hc, localHealthCheckPath)
				}
				got, present := httpCheck["host"]
				if host != "" {
					if got != host {
						t.Errorf("Host = %v, want %q", got, host)
					}
				} else if conflict {
					if !present || got != nil {
						t.Errorf("removing override must patch host:null, got %v", httpCheck)
					}
				} else if present {
					t.Errorf("creation without override must omit host, got %v", httpCheck)
				}
			})
		}
	}

	// The service's own load balancer: the CCM creates it, so it chooses the
	// listener protocol. A shared load balancer's listeners are never set by
	// the CCM, which only adds route references to existing TLS listeners.
	t.Run("own load balancer with TLS hostnames gets TLS routes and TLS listeners", func(t *testing.T) {
		recorder := &sdkRecorder{
			lbName:   lbName,
			listener: listener,
			posts:    map[string]map[string]any{},
			patches:  map[string]map[string]any{},
			deletes:  map[string]bool{},
		}
		o := opts
		o.TLSHostnames = []string{"app.example.com", "*.example.com"}
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, recorder), o); err != nil {
			t.Fatalf("lbEnsure() error = %v", err)
		}
		for requestPath, body := range recorder.posts {
			spec := body["spec"].(map[string]any)
			switch {
			case strings.HasSuffix(requestPath, "/l4Routes"):
				t.Errorf("created an L4 route for a TLS listener")
			case strings.HasSuffix(requestPath, "/tlsRoutes"):
				if got := fmt.Sprint(spec["hostnames"]); got != "[app.example.com *.example.com]" {
					t.Errorf("TLS route hostnames = %s", got)
				}
			case strings.HasSuffix(requestPath, "/loadBalancers"):
				l := spec["listeners"].([]any)[0].(map[string]any)
				ref := fmt.Sprint(l["routeRefs"])
				if l["protocol"] != "TLS" || !strings.Contains(ref, "/tlsRoutes/"+lbRouteName(lbName, listener)) {
					t.Errorf("listener = %v, want protocol TLS referencing the TLS route", l)
				}
			}
		}
		if len(recorder.posts) != 4 {
			t.Errorf("POST count = %d, want pool, service, TLS route and load balancer", len(recorder.posts))
		}
	})

	t.Run("own load balancer with TLS hostnames is patched when it already exists", func(t *testing.T) {
		recorder := &sdkRecorder{
			conflict: true,
			lbName:   lbName,
			listener: listener,
			patches:  map[string]map[string]any{},
			deletes:  map[string]bool{},
		}
		o := opts
		o.TLSHostnames = []string{"app.example.com", "*.example.com"}
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, recorder), o); err != nil {
			t.Fatalf("lbEnsure() error = %v", err)
		}
		routeName := lbRouteName(lbName, listener)

		route, ok := recorder.patches["/loadbalancer/v1alpha2/projects/test-project/regions/se-sto/tlsRoutes/"+routeName]
		if !ok {
			t.Fatalf("TLS route %q was not patched; patches = %v", routeName, recorder.patches)
		}
		spec := route["spec"].(map[string]any)
		if got := fmt.Sprint(spec["hostnames"]); got != "[app.example.com *.example.com]" {
			t.Errorf("patched TLS route hostnames = %s", got)
		}

		lb, ok := recorder.patches["/loadbalancer/v1alpha2/projects/test-project/regions/se-sto/loadBalancers/"+lbName]
		if !ok {
			t.Fatalf("load balancer was not patched; patches = %v", recorder.patches)
		}
		l := lb["spec"].(map[string]any)["listeners"].([]any)[0].(map[string]any)
		if l["protocol"] != "TLS" || !strings.Contains(fmt.Sprint(l["routeRefs"]), "/tlsRoutes/"+routeName) {
			t.Errorf("patched listener = %v, want protocol TLS referencing the TLS route", l)
		}

		// The L4 route of the same name, left from when the port was TCP, is stale.
		if !slices.Contains(recorder.methods, "DELETE /loadbalancer/v1alpha2/projects/test-project/regions/se-sto/l4Routes/"+routeName) {
			t.Errorf("stale L4 route %q was not deleted; requests = %v", routeName, recorder.methods)
		}
	})

	t.Run("patches graph and removes stale listeners", func(t *testing.T) {
		recorder := &sdkRecorder{
			conflict: true,
			lbName:   lbName,
			listener: listener,
			patches:  map[string]map[string]any{},
			deletes:  map[string]bool{},
		}
		if _, err := lbEnsure(context.Background(), testSDKLBClient(t, recorder), opts); err != nil {
			t.Fatalf("lbEnsure() error = %v", err)
		}
		if len(recorder.patches) != 4 {
			t.Errorf("PATCH count = %d, want all four resource types", len(recorder.patches))
		}
		if !recorder.deletes[lbRouteName(lbName, "old-90")] || !recorder.deletes[lbBackendServiceName(lbName, "old-90")] {
			t.Errorf("stale listener resources were not deleted: %v", recorder.deletes)
		}
		if recorder.deletes["another-lb-old-90-route"] || recorder.deletes["another-lb-old-90-svc"] {
			t.Errorf("foreign resources were deleted: %v", recorder.deletes)
		}

		for requestPath, patch := range recorder.patches {
			if strings.Contains(requestPath, "/loadBalancers/") {
				spec := patch["spec"].(map[string]any)
				if _, ok := spec["backendNetwork"]; ok {
					t.Errorf("load balancer patch includes immutable backendNetwork: %v", spec)
				}
			}
		}
	})
}

func TestLBCleanupDiscoversResourcesWithoutLoadBalancer(t *testing.T) {
	const lbName = "ccm-0123456789abcdef01234567"
	// Simulate reconciliation stopping after the subordinate resources were
	// created but before the top-level load balancer was created.
	recorder := &sdkRecorder{
		conflict:            true,
		missingLoadBalancer: true,
		lbName:              lbName,
		listener:            "orphan-80",
		patches:             map[string]map[string]any{},
		deletes:             map[string]bool{},
	}
	if err := lbCleanup(context.Background(), testSDKLBClient(t, recorder), lbName, nil, "test-project"); err != nil {
		t.Fatalf("lbCleanup() error = %v", err)
	}
	for _, name := range []string{
		lbName,
		lbPoolName(lbName),
		lbRouteName(lbName, "orphan-80"),
		lbBackendServiceName(lbName, "orphan-80"),
	} {
		if !recorder.deletes[name] {
			t.Errorf("resource %q was not deleted; deletes=%v", name, recorder.deletes)
		}
	}
}

func countMethod(methods []string, method string) int {
	count := 0
	for _, entry := range methods {
		if strings.HasPrefix(entry, method+" ") {
			count++
		}
	}
	return count
}

func TestLBHasDependents(t *testing.T) {
	const lbName = "ccm-0123456789abcdef01234567"
	for _, tt := range []struct {
		name           string
		pool           bool
		wrongOwner     bool
		route          string
		service        string
		failCollection string
		wantExists     bool
		wantErr        bool
	}{
		{name: "empty"},
		{name: "foreign pool owner", pool: true, wrongOwner: true, wantExists: true, wantErr: true},
		{name: "foreign route owner", route: lbName + "-old-90-route", wrongOwner: true, wantExists: true, wantErr: true},
		{name: "foreign service owner", service: lbName + "-old-90-svc", wrongOwner: true, wantExists: true, wantErr: true},
		{name: "pool", pool: true, wantExists: true},
		{name: "removed port route", route: lbName + "-old-90-route", wantExists: true},
		{name: "removed port service", service: lbName + "-old-90-svc", wantExists: true},
		{name: "foreign resources", route: "another-lb-http-80-route", service: "another-lb-http-80-svc"},
		{name: "pool lookup fails", failCollection: "backendPools", wantErr: true},
		{name: "route discovery fails", failCollection: "l4Routes", wantErr: true},
		{name: "service discovery fails", failCollection: "backendServices", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			labels := map[string]string{"managed-by": "test-project"}
			if tt.wrongOwner {
				labels["managed-by"] = "another-cluster"
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet {
					t.Errorf("existence check mutated cloud resources: %s", req.Method)
				}
				if tt.failCollection != "" && strings.Contains(req.URL.Path, "/"+tt.failCollection) {
					writeJSON(w, http.StatusForbidden, map[string]any{"reason": "forbidden"})
					return
				}
				if strings.Contains(req.URL.Path, "/backendPools/") {
					if tt.pool {
						writeJSON(w, http.StatusOK, map[string]any{"metadata": map[string]any{"id": lbPoolName(lbName), "userLabels": labels}})
					} else {
						writeJSON(w, http.StatusNotFound, map[string]any{"reason": "NotFound"})
					}
					return
				}
				if got := req.URL.Query().Get("labelSelector"); got != "managed-by=test-project" {
					t.Errorf("labelSelector=%q", got)
				}
				name := tt.service
				if strings.HasSuffix(req.URL.Path, "/l4Routes") {
					name = tt.route
				}
				items := []any{}
				if name != "" {
					items = append(items, map[string]any{"metadata": map[string]any{"id": name, "userLabels": labels}})
				}
				writeJSON(w, http.StatusOK, map[string]any{"items": items})
			})
			exists, err := lbHasDependents(context.Background(), testSDKLBClient(t, handler), lbName, "test-project")
			if exists != tt.wantExists || (err != nil) != tt.wantErr {
				t.Fatalf("exists=%v err=%v; want exists=%v error=%v", exists, err, tt.wantExists, tt.wantErr)
			}
		})
	}
}

func TestLBCleanupReportsGatewayNotFound(t *testing.T) {
	gateway := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if path.Base(req.URL.Path) == "loadBalancers" {
			writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"reason": "Not Found"})
	})
	err := lbCleanup(context.Background(), testSDKLBClient(t, gateway), "lb", []string{"http-80"}, "test-project")
	if err == nil || !strings.Contains(err.Error(), `delete load balancer "lb"`) {
		t.Errorf("lbCleanup() error = %v, want a failure to delete the load balancer", err)
	}
}

func TestWaitForReadyReportsReason(t *testing.T) {
	for _, tt := range []struct {
		name       string
		status     int
		conditions []any
		want       string
	}{
		{name: "not ready", status: http.StatusOK, want: "Subnet does not exist (ProvisioningFailed)", conditions: []any{
			map[string]any{"type": "Other", "status": "False", "reason": "No", "message": "no", "lastTransitionTime": "2026-01-01T00:00:00Z"},
			map[string]any{"type": "Ready", "status": "False", "reason": "ProvisioningFailed", "message": "Subnet does not exist", "lastTransitionTime": "2026-01-01T00:00:00Z"},
		}},
		{name: "no condition", status: http.StatusOK, want: "timeout"},
		{name: "lookup fails", status: http.StatusForbidden, want: "API error (403)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &sdkLBClient{owner: "test-project", client: testSDKLBClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeJSON(w, tt.status, map[string]any{
					"metadata": map[string]any{"id": "lb"}, "spec": map[string]any{}, "status": map[string]any{"conditions": tt.conditions},
				})
			}))}
			_, err := client.WaitForReady(context.Background(), "lb", time.Millisecond)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("WaitForReady() error = %v, want %q", err, tt.want)
			}
		})
	}
}

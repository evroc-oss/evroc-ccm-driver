# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.7.1] - 2026-12-21

### Added

- Send `evroc-ccm-driver/<version>` as the User-Agent on evroc API requests.

### Changed

- Upgrade the evroc Go SDK to v0.15.1.

## [0.7.0] - 2026-12-18

### Added

- Set `ccm.evroc.com/lb-type: internal` for one private address per zone. This requires `loadbalancers.backendNetwork`. Use `loadbalancers.frontendNetwork` for separate frontend subnets. IPv6-only Services are supported on dual-stack and IPv6-only clusters.

### Changed

- Update `evroc-go-sdk` to v0.15.0.
- Reject load balancer type changes. Network changes block internal load balancer updates and trigger a warning for external load balancers.
- Report why a load balancer is not ready in the Service's event.

## [0.6.0] - 2026-12-09

### Added

- `ccm.evroc.com/tls-hostnames` annotation: expose a Service through TLS passthrough listeners that route by server name (SNI). Connections for the listed hostnames reach the backend still encrypted; any other server name is rejected by the load balancer. The CCM now also needs permission to manage load balancer TLS routes.
- `ccm.evroc.com/shared-load-balancer` annotation: attach a Service with `tls-hostnames` to the TLS listeners of an existing load balancer instead of creating one, so several Services share one address and are routed by server name. Shared Services publish their TLS hostnames in ingress status and require explicit names without wildcards.

### Changed

- Use evroc Go SDK v0.13.0 (load balancer API v1alpha2). Backend services now always set `ipProtocolSelection` (IPv4, or IPv6 with `stackType: ipv6-only`), which the API requires. Requires Go 1.26 to build.

## [0.5.0] - 2026-12-09

### Changed

- Accept fully-qualified resource refs in `loadbalancers.backendNetwork` (`vpcID` and `subnetID`), so backend networks can live outside the configured project. Bare IDs keep being qualified against the context project.

## [0.4.3] - 2026-12-02

### Fixed

- Keep a CCM-allocated public IP when the Service is deleted if its `ccm.evroc.com/public-ip-ref` annotation names that IP, so a recreated Service (for example after changing `loadbalancers.backendNetwork`) can keep the same address.

## [0.4.2] - 2026-11-19

### Removed

- Drop the unused `context.organization` config field. It is no longer required; existing configs that set it still load, and the value is ignored.

## [0.4.1] - 2026-11-09

### Added

- Support additional controller volumes and volume mounts in the Helm chart, allowing site CA certificates to be mounted for private-CA deployments. Configure the controller environment to use the mounted trust bundle.

## [0.4.0] - 2026-10-26

### Fixed

- Keep health checks plain HTTP with `externalTrafficPolicy: Local` when PROXY protocol is enabled for backend traffic; restore inheritance when switching back to Cluster.

### Changed
- Use evroc Go SDK v0.10.1 for independent health-check PROXY protocol configuration.

## [0.3.4] - 2026-10-26

### Security

- Fix CVE-2026-111943: build with Go 1.27.3, whose `crypto/x509` rejects certificate chains through the compromised eMudhra intermediate CAs.
- Refresh the pinned Alpine 3.21 base image (3.21.9) so the shipped CA trust store drops the compromised eMudhra roots (`ca-certificates` 20261020-r0).

## [0.3.3] - 2026-10-14

- Add `ccm.evroc.com/health-check-host` to override the HTTP health-check Host header, leaving the default to the platform when omitted.
- CCM `InstanceMetadata` interface now errors if a zone is not found for a VM
- CCM controller now only toleratres a smaller number of taints, broadly in line with the [kubernetes guidelines](https://kubernetes.io/blog/2025/02/14/cloud-controller-manager-chicken-egg-problem/#our-recommendations)

## [0.3.2] - 2026-10-12

- Add `ccm.evroc.com/health-check-port` and `ccm.evroc.com/health-check-path` to health check a dedicated Service port and HTTP path.

## [0.3.1] - 2026-10-07

- Build the image without a GitHub token and with Go checksum database verification enabled.

## [0.3.0] - 2026-10-07

- Update dependencies and harden example workloads.

## [0.2.2] - 2026-10-01

- Support `externalTrafficPolicy: Local` by health checking kube-proxy's `healthCheckNodePort` over HTTP.

## [0.2.1] - 2026-09-24

- Add `ccm.identifier` to scope resource ownership, defaulting to the project name.
- Keep `service.kubernetes.io/load-balancer-cleanup` until all managed load balancer resources are gone.

## [0.2.0] - 2026-09-18

- Always delete the CCM-managed public IP with its service.
- Fix Helm image tag fallback to `v<appVersion>`.
- Fix example resource names and images; add README security considerations.
- Disable the metrics endpoint by default (`ccm.metrics.enabled`).
- Limit token minting to the two controller accounts in `kube-system`.

## [0.1.3] - 2026-09-04

## [0.1.2] - 2026-08-07

Initial version.

[Unreleased]: https://github.com/evroc-oss/evroc-ccm-driver/compare/v0.7.1...HEAD
[0.1.2]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.1.2
[0.1.3]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.1.3
[0.2.0]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.2.0
[0.2.1]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.2.1
[0.2.2]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.2.2
[0.3.0]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.3.0
[0.3.1]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.3.1
[0.3.2]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.3.2
[0.3.3]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.3.3
[0.3.4]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.3.4
[0.4.0]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.4.0
[0.4.1]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.4.1
[0.4.2]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.4.2
[0.4.3]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.4.3
[0.5.0]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.5.0
[0.6.0]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.6.0
[0.7.0]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.7.0
[0.7.1]: https://github.com/evroc-oss/evroc-ccm-driver/releases/tag/v0.7.1

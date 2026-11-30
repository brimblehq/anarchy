# Kubernetes node installer (BRI-751/752)

`brimble node install` enrolls a machine through the TLS NodeAgent API and executes Heracle's assigned plan. It does not provision machines. Ordinary CLI commands keep their existing behavior; running the Kubernetes subcommand does not install Nomad, Consul or Vault.

```sh
sudo brimble node check --role server --service-address nodes.example.com:443
sudo brimble node install --role server \
  --service-address nodes.example.com:443 \
  --token-file /etc/brimble/node-token \
  --observability-config /etc/brimble/observability.json
```

Use `--role worker` for a worker. Core supplies the machine's role and provider identity; Heracle assigns `server-init`, `server-join` or `agent`, and the CLI rejects a role/cluster-label mismatch. The first control plane initializes embedded etcd and installs Cilium. Joining control planes join etcd; workers run the k3s agent and do not install etcd tools, API auditing or Cilium Helm manifests. Cilium's DaemonSet subsequently runs on every node. Control planes are tainted when worker capacity exists.

The read-only check validates root, Linux amd64/arm64, Ubuntu 22.04/24.04, kernel >=5.10, systemd, hostname, role-specific CPU/RAM, disk space, synchronized time, conflicting services, required ports, cloud-init identity and outbound TCP reachability. Dedicated hosts can request `--require-virtualization`. `--bring-your-own` makes cloud-init identity optional; a valid machine token is still required. A failed check reports reasons to Heracle before exiting without installation. TCP checks do not prove image access, UDP connectivity or a working cluster network.

Artifacts come from the release plan over HTTPS and must match SHA-256 before installation. Downloads are bounded, cached and retried for transient failures; signed URLs are not included in download errors. Config and the join token live in a private file rather than process arguments. Writes use temporary files and atomic rename. An installation intent permits retry after interruption; unchanged owned installations reuse their cache and avoid restarting k3s. Changing an existing node's identity, version or configuration requires a lifecycle operation and returns `UNIMPLEMENTED`.

Control planes disable flannel, kube-proxy, the bundled network-policy controller, Traefik and ServiceLB in favor of Cilium and later managed components. They enable secrets encryption, local etcd snapshots and API audit logging. Secret/token request bodies are excluded from audit logs. The installer checks the node's actual k3s version and Ready condition, its own healthy voting etcd membership and the pinned Cilium rollout before reporting success. The first server permits one available Cilium operator while peers are still joining. API calls, assignment ownership heartbeats and subprocesses are bounded/cancelable. Continuous health reporting resumes after installation. Automated node removal, upgrades and resizing are outside this work.

## Collectors and external endpoints

Only in-cluster collectors are installed: node-exporter, kube-state-metrics, an OpenTelemetry agent DaemonSet and an OpenTelemetry cluster Deployment. The cluster collector and kube-state-metrics run on control planes. Charts are checksum-pinned and embedded in k3s HelmChart resources; the collector image is digest-pinned. Node-exporter and kube-state-metrics currently use their pinned chart's default image tags, not separately cataloged image digests.

An owner-private JSON file supplies external HTTPS endpoints and per-cluster credential-file paths:

```json
{
  "clusterId": "assigned-cluster-id",
  "tenant": "tenant-id",
  "metricsEndpoint": "https://metrics.example.com/api/v1/write",
  "logsEndpoint": "https://logs.example.com/otlp",
  "metricsTokenFile": "/etc/brimble/metrics-token",
  "logsTokenFile": "/etc/brimble/logs-token",
  "caFile": "/etc/brimble/telemetry-ca.pem"
}
```

`caFile` is optional. Configuration and token files must be regular, bounded and owner-private (0600 on Linux). Embedded credentials, query strings and HTTP endpoints are rejected. `clusterId` must match the assignment; credentials must be scoped by the external receiver to this cluster/tenant. Endpoints receive Prometheus remote-write metrics and Loki-compatible OTLP HTTP logs. The collector reads bearer tokens from Kubernetes Secret references. Credential/configuration changes update a pod annotation so re-applying an assignment rolls collectors; observation alone never applies changes. Supply this configuration on the control plane that receives the component assignment. Missing configuration fails that component batch explicitly.

Metrics cover nodes, Kubernetes object state, Cilium/Hubble, DNS, kubelet/cAdvisor, API servers and etcd. Agents collect pod and API audit logs; the cluster collector collects Kubernetes events. Workload rollout, chart version, collector image, pod readiness, hosting-node readiness and credential/configuration checksum are observed before reporting ready. Readiness does not prove that an external backend accepted or stored telemetry. Prometheus, Loki, Grafana, alert routing, backend deployment and cert-manager are not installed by this command.

The full installer composes DNS and telemetry executors under the existing single component assignment. Unknown components still return `UNIMPLEMENTED`; cluster-autoscaler and headroom executors are still required before the full launch catalog can complete a create. The separate `node components` command retains its DNS-only scope; use `node install` for the combined runtime.

## Optional live network verification

```sh
sudo brimble node verify-network --image 'YOUR_BUSYBOX_IMAGE@sha256:YOUR_VERIFIED_DIGEST'
```

The image must provide `sh`, `wget` and `httpd`. This explicitly creates a random temporary namespace and test pods, uses different Ready nodes when available, requires connectivity, applies deny-all ingress, requires denial, removes the policy and requires connectivity again. Kubernetes execution errors never count as successful denial. The namespace is deleted on success or failure; cleanup failures name it for manual removal. The command does not drain nodes. On a single-node cluster this cannot prove cross-node routing.

## Validation limits

Local tests use temporary files, tiny TLS-served artifact fixtures, simulated OS/Kubernetes commands and in-memory gRPC. They cover preflight refusal, checksum/size failures, cache reuse, repeat installs, role separation, etcd health/name mapping, Cilium rollout gates, collector deletion/drift, credential rotation and network-check cleanup. Fixture artifacts are test inputs; they are never production installers. A bounded private TLA+ model checks verification precedes configuration/start and models retry after a crash.

Before shipping, run Linux CI, a real first-server/join/worker install and restart/resume test, repeat install without a restart, the network check across machines, DNS/node-failure drills, and verify remote metrics/log ingestion with real receiver credentials. These live checks have not run on this laptop. No Docker or VMs are started by the local checks.

Pinned chart interfaces: [Cilium agent](https://github.com/cilium/cilium/blob/v1.20.5/install/kubernetes/cilium/templates/cilium-agent/daemonset.yaml), [Cilium operator](https://github.com/cilium/cilium/blob/v1.20.5/install/kubernetes/cilium/templates/cilium-operator/deployment.yaml), [OTel Collector chart values](https://github.com/open-telemetry/opentelemetry-helm-charts/blob/opentelemetry-collector-0.183.2/charts/opentelemetry-collector/values.yaml).

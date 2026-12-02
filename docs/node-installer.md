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

## API certificate names and network settings

Heracle can now receive `api_endpoint_host` in the cluster spec, for example `api.customer.example` (no scheme or port), and includes it in each control plane's existing `tls_sans` plan field. The installer already writes that list as k3s `tls-san`; there is no second certificate installer. This prepares the certificate to recognize the stable name. It does not allocate DNS, configure the edge proxy, or prove that the endpoint is reachable; BRI-754 still owns that routing work.

Optional `pod_cidr`, `service_cidr` and `cilium_mtu` flow through the same spec/plan. Omitted CIDRs retain k3s's existing IPv4 defaults (`10.42.0.0/16` for pods and `10.43.0.0/16` for Services); zero MTU retains Cilium's automatic detection. Explicit ranges must be canonical, non-overlapping unicast IPv4 networks and must not contain a node address. Pod ranges need enough /24 allocations for the control planes and maximum worker counts. Custom Service ranges also set the cluster DNS address to that range's tenth address, so DNS does not keep an address from the old default range. This option does not add dual-stack pod/service support.

Server plans render explicit ranges as k3s `cluster-cidr`/`service-cidr`; agents omit those server-only settings. The first server passes an explicit MTU through the existing Cilium chart's `MTU` value. This overrides Cilium's detected network MTU; it does not change the host interface MTU, and needs real-provider testing. The existing Kubernetes IPAM mode and local API balancer remain in use. Endpoint/network changes after creation are refused until a lifecycle operation implements them. The installer intent also records the network settings so an MTU change cannot silently rewrite a healthy installation. Deploy the updated Heracle and pinned CLI together before using the new options; older protobuf clients ignore unknown fields.

For BRI-766 evidence, use `brimble node verify-network --require-cross-node --image <digest-pinned-image>`. This reuses the existing allow/deny/allow drill but refuses a same-node fallback and requires two Ready nodes before creating test resources. The flag does not itself prove MTU compatibility or provider-wide connectivity.

References: [k3s network options](https://docs.k3s.io/installation/network-options), [Cilium 1.20 Helm reference](https://docs.cilium.io/en/stable/helm-reference/). These source changes and authored regression tests have not been run live; local tests/builds remain paused.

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

The file-based configuration above remains for legacy installations. New managed plans supply credentials over the authenticated node channel, as described below. Heracle's gateway binds each credential to a trusted cluster/tenant, prefixes stored metric names with `brimble_k8s_` and filters log identity attributes; do not configure nodes with the platform backend administrator credential. Metrics and logs now use bounded persistent queues, as described under ingestion reliability below. See Heracle's `docs/cluster-observability.md` for the receiver contract and live acceptance checks.

The full installer composes DNS, telemetry and scaling executors under the existing single component assignment. Unknown components still return `UNIMPLEMENTED`. Autoscaler/headroom installation requires the configuration and prerequisites in [node-scaling-components.md](node-scaling-components.md); the production scaling backend and its live validation remain unfinished. The separate `node components` command retains its DNS-only scope; use `node install` for the combined runtime.

## etcd snapshots (control planes)

On `--role server`, `node install` also polls the cluster service's `NodeAgent/GetSnapshotTask` about once a minute (BRI-792). For each task it:
1. runs `k3s etcd-snapshot save --name brimble-<id>`;
2. encrypts the file with age to the cluster's public recipient;
3. uploads it with the task's one-object pre-signed HTTPS URL;
4. deletes its local copies;
5. reports the ciphertext size and SHA-256, the k3s version and the SHA-256 of `/var/lib/rancher/k3s/server/token`.

The node never receives storage credentials or the decryption key, and the upload URL is never logged or reported back; failure reports strip it. Plain-HTTP URLs, invalid IDs or recipients, and ciphertext over the task's size limit are refused before or during the snapshot. Temporary files live in `/var/lib/rancher/brimble/snapshots` (0700). k3s's own scheduled local snapshots (every 6 hours, keep 8) are unchanged. Scheduling, verification, retention and alerts are in Heracle's `docs/etcd-snapshots.md`.

## Optional live network verification

```sh
sudo brimble node verify-network --image 'YOUR_BUSYBOX_IMAGE@sha256:YOUR_VERIFIED_DIGEST'
```

The image must provide `sh`, `wget` and `httpd`. This explicitly creates a random temporary namespace and test pods, uses different Ready nodes when available, requires connectivity, applies deny-all ingress, requires denial, removes the policy and requires connectivity again. Kubernetes execution errors never count as successful denial. The namespace is deleted on success or failure; cleanup failures name it for manual removal. The command does not drain nodes. On a single-node cluster this cannot prove cross-node routing.

## Validation limits

Local tests use temporary files, tiny TLS-served artifact fixtures, simulated OS/Kubernetes commands and in-memory gRPC. They cover preflight refusal, checksum/size failures, cache reuse, repeat installs, role separation, etcd health/name mapping, Cilium rollout gates, collector deletion/drift, credential rotation and network-check cleanup. Fixture artifacts are test inputs; they are never production installers. A bounded private TLA+ model checks verification precedes configuration/start and models retry after a crash.

Before shipping, run Linux CI, a real first-server/join/worker install and restart/resume test, repeat install without a restart, the network check across machines, DNS/node-failure drills, and verify remote metrics/log ingestion with real receiver credentials. These live checks have not run on this laptop. No Docker or VMs are started by the local checks.

Pinned chart interfaces: [Cilium agent](https://github.com/cilium/cilium/blob/v1.20.5/install/kubernetes/cilium/templates/cilium-agent/daemonset.yaml), [Cilium operator](https://github.com/cilium/cilium/blob/v1.20.5/install/kubernetes/cilium/templates/cilium-operator/deployment.yaml), [OTel Collector chart values](https://github.com/open-telemetry/opentelemetry-helm-charts/blob/opentelemetry-collector-0.183.2/charts/opentelemetry-collector/values.yaml).

## Runtime telemetry toggles

New managed plans carry telemetry endpoints, tenant, metrics/logs tokens and a revision over the authenticated TLS node channel. Core no longer writes telemetry first-boot files. The CLI reads plan credentials into memory, applies only the Kubernetes Secret and uses a checksum to roll collectors. The legacy --observability-config flag remains for rolling compatibility; managed plans override it.

Only the assigned control-plane component executor receives credentials. Reports include the revision; stale assignments are cancelled and cannot acknowledge a newer choice. Update the component executor to this revision-aware CLI before enabling runtime toggles.

A disabled plan explicitly removes the four telemetry components. Removal deletes only Brimble HelmCharts/Secret with matching cluster/component/release ownership labels and observes Helm resources gone before reporting Removed. DNS, the shared namespace and customer monitoring are preserved. API errors, leftover resources and malformed observations cannot count as successful removal. Offline nodes/controllers can delay cleanup while Heracle has already revoked ingestion. New tokens after re-enable trigger a new collector rollout. See Heracle docs/cluster-observability.md for rollout and live acceptance requirements.

## Ingestion reliability

The pinned collector 0.165.0 uses a separate fsync-backed OTLP queue per signal. Each queue admits up to 64 MiB of serialized payloads and its bbolt file has a 256 MiB on-disk cap. Batching occurs after persistent enqueue: 128 KiB minimum, 1 MiB maximum and a one-second flush, with one consumer. Retryable failures retry with exponential backoff and jitter, starting at five seconds and capped at thirty seconds, without a retry-age cutoff. Full queues reject enqueue instead of growing indefinitely. File-log receivers retry and retain offsets; Prometheus scrapes and Kubernetes events have their own source replay limits.

The rollout/readiness checksum includes both rendered collector pipelines as well as endpoints and credentials. Collectors with unchanged credentials but an older pipeline cannot acknowledge the reliability configuration before the updated workload and pods are observed.

Roll out the matching updated CLI to the component executor and reapply the component assignment to upgrade existing collectors. Updating the gateway alone does not rewrite collector values. Publishing/pinning the CLI archive and upgrading running node services are deployment steps; this change does not add a node-agent auto-updater.

Metrics pass through a localhost-only OTLP receiver at `127.0.0.1:14318` to synchronous remote write. Its async queue and retry loop are disabled; the durable outer queue owns retries and only retires records when the synchronous path returns. Remote-write splits requests at 3 MiB and sends one at a time. The native remote-write WAL is unused because it lacks a disk cap in this version. There is no async batch processor before durable enqueue or after the localhost receiver. An uncertain upstream response can still cause duplicate delivery; this is not exactly-once storage.

Each release mounts its own `/var/lib/rancher/brimble/telemetry/<owner-hash>/<release>` host directory at `/var/lib/brimble-telemetry`. The owner hash binds cluster ID and tenant, so machine reuse does not replay another owner's retained data; token rotation keeps the same path. Agents also persist pod/audit log offsets in separate checkpoint files, capped at 16 MiB per receiver database. Queue subdirectories are 0700. The collector runs as root to access the dedicated host paths and log files, with privilege escalation disabled, no Linux capabilities and a read-only root filesystem. The cluster collector uses a Recreate rollout so two replicas do not share a writable queue. OTLP service ports are disabled; the internal metrics endpoint binds the pod IP on port 8888 and is scraped through pod discovery, without hostPort/NodePort exposure.

Persistence survives a process/pod restart on the same node and disk. It does not follow a rescheduled deployment to another node, replicate data or reserve disk space. A full host disk can still affect the node before the per-file limits are reached. Disabled workloads leave host-local buffers behind; re-enable may replay retained data. Disabling telemetry is not a request to erase buffered or historical records. Automatic buffer cleanup, source-file retention and disk capacity must be considered operationally.

Run ordinary telemetry/component tests with `go test -race ./internal/nodetelemetry ./internal/nodecomponents`. Optional tests use `BRIMBLE_TELEMETRY_COLLECTOR` (the 0.165.0 executable), `BRIMBLE_TELEMETRY_HELM` and `BRIMBLE_TELEMETRY_CHART` (the catalog-pinned 0.183.2 archive). `TestPinnedCollectorChartValidation` renders both releases and invokes the actual collector's validate command. `TestCollectorReplaysMetricsAndLogsAfterOutageAndCrash` starts a local collector process and a failing TLS test backend, tests queue overflow, kills/restarts the process and requires replay without a second producer send. They do not download dependencies or touch a cluster. **They have not been run yet**; run them before rolling out these collector settings, because a setting the pinned collector rejects stops every collector from starting. Use checksum-verified artifacts outside the repository. A real Kubernetes, gateway and Prometheus/Loki acceptance run remains required.

Pinned interfaces: [OTLP queue and batching](https://github.com/open-telemetry/opentelemetry-collector/blob/v0.165.0/exporter/exporterhelper/README.md), [file storage and disk caps](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/v0.165.0/extension/storage/filestorage/README.md), [remote-write exporter](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/v0.165.0/exporter/prometheusremotewriteexporter/README.md).

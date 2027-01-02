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

## WireGuard network

Every cluster runs on its own WireGuard network. `node install` joins it before installing k3s, for both managed and bring-your-own machines:
1. It creates a key in `/etc/brimble/wireguard/private.key` (0600; only the public key is sent). Managed machines omit the endpoint so Heracle uses the public IP recorded by Core and UDP 51820. Bring-your-own machines register `--wireguard-endpoint` (default: the primary address and UDP 51820); managed machines cannot override it.
2. It asks `NodeAgent/GetNetwork` for its private address and peers, retrying until the cluster service has them.
3. It installs `wireguard-tools` and `iptables` with apt if `wg` or `iptables-restore` is missing.
4. It creates `wg0` with `ip`, passes the configuration (which holds the private key) to `wg syncconf` on stdin, and brings the interface up with MTU 1420.
5. It filters what arrives on `wg0` through the `BRIMBLE-WG0` iptables chain: replies to its own connections, ping, and the ports the cluster service lists; everything else is dropped. The chain is replaced in one `iptables-restore --noflush`, and `INPUT` jumps to it once.
6. It enables `brimble-wireguard.service`, which runs `brimble node wireguard-up` at boot to restore the saved network before k3s starts, and keeps polling for peer changes.
7. With every poll (15 seconds) it checks that `wg0` exists, is up, and still has its address and exactly its peers. If not, it applies the network again without a reboot. While the cluster service can't be reached, it uses the last known network. A peer that doesn't answer a ping never causes this.

Configuration from the cluster service is checked before use: keys, endpoints, allowed addresses, port, MTU and allowed ports (TCP or UDP, 1..65535). Anything that could add lines to the WireGuard configuration or the firewall rules is refused, and so is a network with no address. Bring-your-own machines on different networks must supply an endpoint other machines can reach over UDP; registration returns a warning for a private or carrier-grade NAT endpoint, and the CLI prints it. `--bring-your-own` controls enrollment and the cloud-init identity check.

Every health report also carries what `wg0` sees of each peer: its last handshake, where its packets last came from, and the bytes received from and sent to it (`wg show wg0 latest-handshakes`, `endpoints` and `transfer`, never `wg show dump`, which prints the private key). The agent also pings each peer's `wg0` address once (`ping -c 1 -W 1 -I wg0`, up to 16 at a time) and reports whether the reply came back. A reply needs packets both ways, so it catches a tunnel that handshakes but carries nothing one way; the byte counts can't, because they include handshake packets. Without a `ping` program the agent reports no probe and the cluster service judges on bytes. The cluster service uses it to say which nodes can't reach each other and to learn the outside address of a machine behind NAT. A node whose WireGuard can't be read reports no peers and sets `wireguard_peers_unknown`, so the cluster service can alert when that lasts. There is no NAT relay or live multi-machine acceptance in this change.

## Self-enrollment (bring-your-own machines)

A bring-your-own machine has no machine token at first. The install command from the dashboard carries the cluster's join token in `BRIMBLE_JOIN_TOKEN` (or a 0600 file given with `--join-token-file`), never as a flag value. When `--token-file` doesn't exist yet, `node install --bring-your-own`:
1. creates the WireGuard key and finds the endpoint;
2. calls `NodeAgent/Enroll` with the join token, its hostname, key and endpoint, retrying while the service is unavailable;
3. checks the role it was given matches `--role` (which may be left out: the join token decides it);
4. saves its role next to the token file (`<token-file>.role`), then the machine token to `--token-file` (0600, written to a temporary file and linked into place, never replacing an existing file);
5. reconnects with the machine token and installs as usual.

When the token file already exists, the join token is ignored, so rerunning the command is safe. Without `--role`, the saved role is used; a machine enrolled by an older CLI has none and still needs `--role`. An enrollment retried after a lost reply gets the same node and a new token. A refused join token, a full role and a cluster that is no longer being created stop the command with a clear message. Join tokens are refused without `--bring-your-own`.

## Replacing the first-boot token (managed machines)

A managed machine gets its first token from cloud-init, so a copy stays in the provider's metadata service. `node install` asks Heracle to replace it (`RegisterRequest.rotate_token`):

1. Register with the first-boot token. Heracle returns a new token in `machine_token`.
2. The installer saves it over `--token-file`: a temporary 0600 file in the same folder, synced, renamed into place, then the folder is synced. A reader sees the old token or the new one, never part of either.
3. Every connection (`node install`, `node components`) reads the token file again before each call if the file changed (inode, size or modification time), so the next call uses the new token. Heracle then stops accepting the first-boot token. Before that it is accepted for Register only, so a machine that lost the reply can ask again.

Only Register's reply can change the file. No error from Heracle makes the CLI change the token, write or delete the file, go back to an older token, re-enroll, or call another address: `Unauthenticated` is retried with backoff like any other error. A token file that changes into something invalid or disappears keeps the token in memory and logs a warning. Bring-your-own machines already hold a Heracle-made token and keep it. Older CLI versions don't ask, and keep the first-boot token.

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

## Removing Brimble from a machine

`sudo brimble node uninstall --yes` removes everything `node install` added:

1. It stops and disables `brimble-node`, `k3s` or `k3s-agent`, and `brimble-wireguard`.
2. It ends the cluster's containers: every process under k3s's containerd shims. Other containers on the machine (Docker, Podman) are left alone. It stops here if k3s, the agent or one of these processes still runs after waiting.
3. It unmounts Kubernetes' mounts (deepest first) and reads the list of mounts again. It stops here if anything is still mounted under a path that it deletes, or if it can't read the list: deleting would reach into that disk or network share. Then it deletes `wg0` and Cilium's interfaces.
4. It removes Kubernetes, Cilium and `BRIMBLE-WG0` firewall rules and keeps every other rule.
5. It deletes a fixed list of paths: k3s, `brimble-etcdctl`, `/etc/rancher/k3s`, `/etc/rancher/node`, `/var/lib/rancher` (cluster data, etcd, local volumes, backups, telemetry buffers), `/var/lib/kubelet`, `/run/k3s`, Cilium's state and CNI config, `/etc/brimble-telemetry` and the unit files.
6. Last, it deletes `/etc/brimble` (tokens, WireGuard keys, the note below) and the CLI itself, unless you pass `--keep-cli`. If `/var/lib/rancher` could not be deleted, it keeps both, so you can run the uninstall again and the server never looks new while old cluster data is left.

It deletes all cluster data on the machine, including local volumes, so it refuses to run without `--yes`. `--dry-run` prints every step without changing anything. When it stops at step 2 or 3, no file was deleted: do what the message says, or restart the server, and run the same command again. After that, a failed step doesn't stop the others, and all failures are reported at the end.

If you mounted your own disk at or under `/var/lib/rancher`, unmount it first. Its files are kept, so erase the old cluster's data on it yourself before you use it for a new cluster.

If the cluster is still running, remove the machine from the cluster first. Otherwise it stays in the cluster as a node that's never ready.

### Servers removed from their cluster (bring-your-own machines)

Removing a bring-your-own server from its cluster never wipes it. Its old token no longer works, so the agent leaves a note in `/etc/brimble/removed` (0600, plain text, no token):

- `Status: detached`: written after the agent stopped k3s for a worker detach, or found that it was never installed. The agent still runs, and may start again: Heracle repeats the detach until it receives the result.
- `Status: removed, Kubernetes stopped`: written when Heracle says that this server was removed from its cluster. The agent then stops and disables k3s and ends its containers, because the cluster goes on and may run the same apps elsewhere. It deletes no data. If a step fails or is interrupted, the agent keeps the note and exits with status 69, so systemd starts it again. Every start tries the stop again before anything else and never joins or enrolls. Only when the stop worked does it exit with status 78.
- `Status: removed`: written when Heracle says only that the credential was revoked, which is also what a deleted cluster looks like. Kubernetes is left as it is.

  Both are written at enrollment, at registration or at any later call. `node install --bring-your-own` then refuses to start with exit status 78, so systemd doesn't restart it. It changes nothing except finishing the stop described above.

Only an explicit revocation counts. An unknown token, an outage or a proxy's 403 never writes the file, and managed machines never get it. If the file can't be written, the agent logs that and carries on.

To use the server again, run `sudo brimble node uninstall --yes` and then the install command. The uninstall removes the note with the rest of `/etc/brimble`. It also erases the old cluster's data, including local volumes, so copy anything you need first.

## Storage and load balancers (BRI-773)

Brimble can't give bring-your-own machines network disks or a provider load balancer, so these clusters keep k3s's bundled defaults. Heracle marks their install plans `bring_your_own`, and the installer then leaves the bundled service load balancer (`servicelb`) on; provider clusters keep it off. Local-path storage is on for every cluster.

- **Volumes live on one machine's disk.** A `PersistentVolumeClaim` gets a folder on the node its pod first runs on. If that machine is lost or wiped, the data is gone, and the pod can only run on that node. Tell customers this before they create the cluster.
- **`LoadBalancer` services** are served on the nodes' own addresses: k3s runs a small pod on each node that forwards the service's ports, so the machines' firewalls must allow them.
- Customers may install their own storage driver or load balancer (for example Longhorn, or MetalLB after disabling `servicelb` themselves). Brimble doesn't support or upgrade them.
- Not yet proven on a live cluster: the bundled load balancer alongside Cilium's kube-proxy replacement. The done-when check is a volume claim and a `LoadBalancer` service both working on a fresh bring-your-own cluster.

The node also guards its load balancer listener. The chain `BRIMBLE-LB`, reached from `INPUT` for TCP 10443 on every interface, accepts only the load balancer machines named in the network configuration (`load_balancer_sources`) and drops the rest. It is applied with `iptables` and, when the kernel has IPv6, `ip6tables`, because the listener accepts both. An empty list keeps the port shut. Machines behind a customer's own router or cloud firewall must also allow TCP 10443 from those addresses.

Every node except a bring-your-own one also runs that listener. Once the network configuration names a load balancer source, the agent downloads Envoy 1.37.0 (pinned by SHA-256) to `/usr/local/bin/brimble-envoy`, makes a key, gets a six-hour certificate from Heracle, and starts `brimble-lb-envoy.service` under its own user without any capability. The agent renews the certificate every four hours without a restart. Envoy gets its routes through a socket the agent serves in `/run/brimble-lb`, so it never holds the machine's token, and `/etc/brimble` is hidden from it. The machine needs outbound HTTPS to the download host and about 100 MB of disk. Only amd64 is pinned: an arm64 node logs that it can't serve load balancers, and the edges use the other nodes. A node that reboots while Heracle is unreachable has no routes until Heracle is back.

A control plane also writes each Service's reserved public address to its `status.loadBalancer` every 30 seconds, so `kubectl get svc` shows the EXTERNAL-IP. It patches only Services whose status differs, puts the Service UID in the patch so a recreated Service of the same name is refused, and skips bring-your-own machines, where k3s's servicelb writes that field. An address that loses its reservation is not cleared yet.

## Managed optional add-ons

The server disables the k3s packages `metrics-server` and `local-storage`. The runtime add-on manager applies the release-pinned images from the k3s bundle using templates adapted from [k3s v1.36.6+k3s1](https://github.com/k3s-io/k3s/tree/v1.36.6%2Bk3s1/manifests). The templates use distinct names and ownership labels. The APIService and StorageClass keep their standard names. A conflicting owner blocks installation.

The manager keeps relay settings in the `kube-system/brimble-cilium` HelmChartConfig. It changes only Hubble relay values and leaves Hubble metrics on. The disabled override explicitly sets enabled to false so the Helm controller sees a change. The Cilium installer and upgrade job continue to own the base HelmChart. Verify the relay deployment and service disappear after disable and that the collector still receives Hubble metrics.

On managed clusters without managed storage, a warning-only admission policy advises on PVCs that lack a default StorageClass. It does not reject static binding. Disabling local-path preserves PVs, PVCs and files, and stops provisioning and automated cleanup. Without metrics-server or a compatible resource metrics API, kubectl top and CPU/memory-based HPA stop working. BYO clusters retain the packaged metrics-server and local-path defaults.

Every other add-on is one Helm chart, described by the release record: the pinned chart and images, the chart's values and the Deployments to check. The assignment carries that description in `chart_addons`, so a new chart add-on needs no agent release. Control planes report the `chart-addons` capability while their access gate is in force, and only those install chart add-ons, so bring-your-own clusters can't have them. The chart runs as release `addon-<add-on>` in `brimble-addons`, which customers can't change. Its pods follow the same network and Pod Security rules as customer pods. Its Deployments need the usual `helm.sh/chart` label and a single container each, and the add-on is never ready while one of its pods runs an image the release doesn't pin. Charts install with cluster-admin rights, so publishing a record renders the chart and refuses anything beyond namespaced objects in `brimble-addons`.

Headlamp is a web UI for the cluster and the first add-on installed this way. People paste their cluster login into it, which is one reason customers can't change that namespace. Its own account has no permissions: everyone signs in with the token from their kubeconfig, so each person sees what their role allows, and the login ends when that token does. Every member may port-forward to it:

```
kubectl port-forward -n brimble-addons svc/headlamp 8080:80
kubectl config view --raw --minify -o jsonpath='{.users[0].user.token}'
```

Removing a chart add-on uninstalls its release and keeps the namespace.

## Ingestion reliability

The pinned collector 0.165.0 uses a separate fsync-backed OTLP queue per signal. Each queue admits up to 64 MiB of serialized payloads and its bbolt file has a 256 MiB on-disk cap. Batching occurs after persistent enqueue: 128 KiB minimum, 1 MiB maximum and a one-second flush, with one consumer. Retryable failures retry with exponential backoff and jitter, starting at five seconds and capped at thirty seconds, without a retry-age cutoff. Full queues reject enqueue instead of growing indefinitely. File-log receivers retry and retain offsets; Prometheus scrapes and Kubernetes events have their own source replay limits.

The rollout/readiness checksum includes both rendered collector pipelines as well as endpoints and credentials. Collectors with unchanged credentials but an older pipeline cannot acknowledge the reliability configuration before the updated workload and pods are observed.

Roll out the matching updated CLI to the component executor and reapply the component assignment to upgrade existing collectors. Updating the gateway alone does not rewrite collector values. Publishing/pinning the CLI archive and upgrading running node services are deployment steps; this change does not add a node-agent auto-updater.

Metrics pass through a localhost-only OTLP receiver at `127.0.0.1:14318` to synchronous remote write. Its async queue and retry loop are disabled; the durable outer queue owns retries and only retires records when the synchronous path returns. Remote-write splits requests at 3 MiB and sends one at a time. The native remote-write WAL is unused because it lacks a disk cap in this version. There is no async batch processor before durable enqueue or after the localhost receiver. An uncertain upstream response can still cause duplicate delivery; this is not exactly-once storage.

Each release mounts its own `/var/lib/rancher/brimble/telemetry/<owner-hash>/<release>` host directory at `/var/lib/brimble-telemetry`. The owner hash binds cluster ID and tenant, so machine reuse does not replay another owner's retained data; token rotation keeps the same path. Agents also persist pod/audit log offsets in separate checkpoint files, capped at 16 MiB per receiver database. Queue subdirectories are 0700. The collector runs as root to access the dedicated host paths and log files, with privilege escalation disabled, no Linux capabilities and a read-only root filesystem. The cluster collector uses a Recreate rollout so two replicas do not share a writable queue. OTLP service ports are disabled; the internal metrics endpoint binds the pod IP on port 8888 and is scraped through pod discovery, without hostPort/NodePort exposure.

Persistence survives a process/pod restart on the same node and disk. It does not follow a rescheduled deployment to another node, replicate data or reserve disk space. A full host disk can still affect the node before the per-file limits are reached. Disabled workloads leave host-local buffers behind; re-enable may replay retained data. Disabling telemetry is not a request to erase buffered or historical records. Automatic buffer cleanup, source-file retention and disk capacity must be considered operationally.

Run ordinary telemetry/component tests with `go test -race ./internal/nodetelemetry ./internal/nodecomponents`. Optional tests use `BRIMBLE_TELEMETRY_COLLECTOR` (the 0.165.0 executable), `BRIMBLE_TELEMETRY_HELM` and `BRIMBLE_TELEMETRY_CHART` (the catalog-pinned 0.183.2 archive). `TestPinnedCollectorChartValidation` renders both releases and invokes the actual collector's validate command. `TestCollectorReplaysMetricsAndLogsAfterOutageAndCrash` starts a local collector process and a failing TLS test backend, tests queue overflow, kills/restarts the process and requires replay without a second producer send. They do not download dependencies or touch a cluster. **They have not been run yet**; run them before rolling out these collector settings, because a setting the pinned collector rejects stops every collector from starting. Use checksum-verified artifacts outside the repository. A real Kubernetes, gateway and Prometheus/Loki acceptance run remains required.

Pinned interfaces: [OTLP queue and batching](https://github.com/open-telemetry/opentelemetry-collector/blob/v0.165.0/exporter/exporterhelper/README.md), [file storage and disk caps](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/v0.165.0/extension/storage/filestorage/README.md), [remote-write exporter](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/v0.165.0/exporter/prometheusremotewriteexporter/README.md).

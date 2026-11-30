# Kubernetes node installer (BRI-751/752)

`brimble node install` enrolls a machine through the TLS NodeAgent API and executes Heracle's assigned plan. It does not provision machines. Ordinary CLI commands keep their existing behavior; running the Kubernetes subcommand does not install Nomad, Consul or Vault.

```sh
sudo brimble node check --role server --service-address nodes.example.com:443
sudo brimble node install --role server \
  --service-address nodes.example.com:443 \
  --token-file /etc/brimble/node-token
```

Use `--role worker` for a worker. Core supplies the machine's role and provider identity; Heracle assigns `server-init`, `server-join` or `agent`, and the CLI rejects a role/cluster-label mismatch. The first control plane initializes embedded etcd and installs Cilium. Joining control planes join etcd; workers run the k3s agent and do not install etcd tools, API auditing or Cilium Helm manifests. Cilium's DaemonSet subsequently runs on every node. Control planes are tainted when worker capacity exists.

The read-only check validates root, Linux amd64/arm64, Ubuntu 22.04/24.04, kernel >=5.10, systemd, hostname, role-specific CPU/RAM, disk space, synchronized time, conflicting services, required ports, cloud-init identity and outbound TCP reachability. Dedicated hosts can request `--require-virtualization`. `--bring-your-own` makes cloud-init identity optional; a valid machine token is still required. A failed check reports reasons to Heracle before exiting without installation. TCP checks do not prove image access, UDP connectivity or a working cluster network.

Artifacts come from the release plan over HTTPS and must match SHA-256 before installation. Downloads are bounded, cached and retried for transient failures; signed URLs are not included in download errors. Config and the join token live in a private file rather than process arguments. Writes use temporary files and atomic rename. An installation intent permits retry after interruption; unchanged owned installations reuse their cache and avoid restarting k3s. Changing an existing node's identity, version or configuration requires a lifecycle operation and returns `UNIMPLEMENTED`.

Control planes disable flannel, kube-proxy, the bundled network-policy controller, Traefik and ServiceLB in favor of Cilium and later managed components. They enable secrets encryption, local etcd snapshots and API audit logging. Secret/token request bodies are excluded from audit logs. The installer checks the node's actual k3s version and Ready condition, its own healthy voting etcd membership and the pinned Cilium rollout before reporting success. The first server permits one available Cilium operator while peers are still joining. API calls, assignment ownership heartbeats and subprocesses are bounded/cancelable. Continuous health reporting resumes after installation. Automated node removal, upgrades and resizing are outside this work.

The component assignment still uses the DNS executor from the preceding milestone. Other component types explicitly fail until their executors exist, so the full launch catalog cannot yet complete a create. Observability collectors are a separate follow-up.

## Optional live network verification

```sh
sudo brimble node verify-network --image 'YOUR_BUSYBOX_IMAGE@sha256:YOUR_VERIFIED_DIGEST'
```

The image must provide `sh`, `wget` and `httpd`. This explicitly creates a random temporary namespace and test pods, uses different Ready nodes when available, requires connectivity, applies deny-all ingress, requires denial, removes the policy and requires connectivity again. Kubernetes execution errors never count as successful denial. The namespace is deleted on success or failure; cleanup failures name it for manual removal. The command does not drain nodes. On a single-node cluster this cannot prove cross-node routing.

## Validation limits

Local tests use temporary files, tiny TLS-served artifact fixtures, simulated OS/Kubernetes commands and in-memory gRPC. They cover preflight refusal, checksum/size failures, cache reuse, repeat installs, role separation, etcd health/name mapping, Cilium rollout gates and network-check cleanup. Fixture artifacts are test inputs; they are never production installers. A bounded private TLA+ model checks verification precedes configuration/start and models retry after a crash.

Before shipping, run Linux CI, a real first-server/join/worker install and restart/resume test, repeat install without a restart, the network check across machines, DNS/node-failure drills. These live checks have not run on this laptop. No Docker or VMs are started by the local checks.

Pinned chart interfaces: [Cilium agent](https://github.com/cilium/cilium/blob/v1.20.5/install/kubernetes/cilium/templates/cilium-agent/daemonset.yaml), [Cilium operator](https://github.com/cilium/cilium/blob/v1.20.5/install/kubernetes/cilium/templates/cilium-operator/deployment.yaml).

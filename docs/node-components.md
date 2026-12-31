# DNS component milestone (BRI-767)

This is the DNS component executor for an **already installed, registered k3s control-plane server**. The separate [`node install` command](node-installer.md) enrolls machines and composes DNS with telemetry. This focused command does not install k3s or enroll a machine. The ordinary CLI release process includes both commands.

```sh
sudo brimble node components \
  --service-address nodes.example.com:443 \
  --token-file /etc/brimble/node-token
```

The endpoint must use TLS; `--ca-file` accepts a private CA. The token file must be private to its owner (0600 on Linux). No browser login, customer API key or join token in argv is required. `--once` executes or observes one assignment and exits; the default keeps observing every 15 seconds. `--install-timeout` bounds an installation (default five minutes). Both k3s and its admin kubeconfig must already exist; their paths can be overridden with `--k3s` and `--kubeconfig`.

## Batch contract

Heracle still sends one `components` batch. The CLI reports each component's **observed** name, version, image, readiness and diagnostic detail through `ReportRequest.components`. A batch succeeds only when every requested component matches its pin and is ready. Only `dns-autoscaler` has an executor in this milestone. Other requested components are reported as `UNIMPLEMENTED`, and a partial batch is reported failed, never succeeded. The launch release catalog contains other components, so this milestone alone cannot complete a fresh cluster create.

The command requires an existing node registration. An `install` assignment is refused: the full installer must handle it first. While applying a component assignment, the command sends `running` reports every 15 seconds. If Heracle rejects a stale assignment, the kubectl subprocess is canceled. After a successful batch, Heracle returns `WAIT` with the desired plan so an observer can resume after restarting without reinstalling resources. A released machine exits. API calls have deadlines, transient failures retry, and the command never uses SSH.

## What DNS installs

The rendered JSON list includes the upstream cluster-proportional-autoscaler Deployment, its ServiceAccount and RBAC, the linear-policy ConfigMap, a CoreDNS disruption budget, and a preferred CoreDNS pod anti-affinity rule. The controller image is taken from the release record and must contain both its version tag and a SHA-256 digest.

DNS stays in `kube-system`: the upstream controller's namespace applies to both its ConfigMap and its target Deployment. It needs to scale the existing k3s CoreDNS Deployment there. Its RBAC can read nodes and scale only `deployment/coredns`; it cannot modify other deployments or secrets. Other future managed components can use a dedicated namespace.

Policy is the same as the lab: 64 cores or eight nodes per DNS replica, minimum one, at least two when there is more than one node, and include cordoned nodes. Kubernetes' upstream controller computes and changes the replica count. Our manifests **omit CoreDNS replicas**, so repeated apply does not overwrite its scaling decisions.

Apply uses server-side field ownership (`brimble-dns`) and fixed manifests with no timestamps. The installer takes ownership of these explicitly managed fields; it leaves other CoreDNS fields to k3s. Observation does not write. It checks every resource is present, the observed controller image matches the release, its rollout and pod are ready, the policy is unchanged, and enough Ready CoreDNS copies run on Ready machines, spread across at least two machines in a multi-node cluster. Removal, wrong images and lost readiness are reported to Heracle; fleet alert routing and general upgrade/rollback are outside this milestone.

## Drain guard

```sh
sudo brimble node components check-drain --node worker-1
```

This read-only guard refuses the drain if no non-terminating Ready DNS pod exists on another Ready machine. Future node-lifecycle commands must call this before draining. It does not itself drain, power off or delete a machine. API readiness is an observation, not proof that an unreachable machine is fenced.

## Validation

Tests use simulated Kubernetes responses and an in-memory gRPC server. They cover pinned manifests, repeat rendering, missing resources, image drift, API errors, node failure, drain safety, incomplete batches, restart observation and cancellation after assignment loss. These do **not** prove live DNS resolution or real kubectl server-side apply behavior. Before shipping, run the command on Linux with an existing cluster, verify repeated apply leaves the Deployment unchanged, delete a managed resource and check its reported result, and repeat the lab's DNS/node-failure drill while probing DNS resolution and workload traffic.

Canonical protocol: `heracle/proto/node.proto`, copied unchanged into `proto/node.proto`. `make proto` maps its Go package into this repository. Upstream behavior: [cluster-proportional-autoscaler v1.10.3](https://github.com/kubernetes-sigs/cluster-proportional-autoscaler/blob/v1.10.3/README.md), [kubectl apply](https://kubernetes.io/docs/reference/kubectl/generated/kubectl_apply/).

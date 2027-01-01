# Autoscaler and headroom installation (BRI-767)

The existing `node install` component batch now dispatches `cluster-autoscaler` and `headroom-pause` to `internal/nodescaling`, alongside DNS and telemetry. It preserves the assignment ID, desired release pins and one observed result per component. The standalone DNS command keeps its original scope.

The node agent installs and observes the controller and spare-capacity workloads. Heracle supplies the scaling policy. Billing and node removal decisions stay outside the agent.

## Autoscaler configuration

Supply an owner-private configuration file with `brimble node install --autoscaler-config /etc/brimble/autoscaler.json`:

```json
{
  "clusterId": "assigned-cluster-id",
  "providerAddress": "scaling.example:443",
  "caFile": "/etc/brimble/scaling-ca.crt",
  "certificateFile": "/etc/brimble/scaling-client.crt",
  "keyFile": "/etc/brimble/scaling-client.key"
}
```

Files must be bounded regular files and private to their owner (0600 on Linux). The configuration must match the assigned cluster. A CA, valid client-auth certificate and matching key are required; missing credentials fail before scaling resources are applied. There is no insecure transport fallback.

The installer creates a Secret in `brimble-system` using base64 `data`, with the upstream externalgrpc `address`, `key`, `cert`, `cacert` and `grpc_timeout` fields. Credentials are mounted from files, not placed in arguments or environment variables. Apply/read errors are redacted because Kubernetes admission errors can echo the Secret. Credential-file rotation changes a checksum in the controller's pod template; observe detects an old Secret/template and a subsequent apply rolls it out. Changes to the configuration file's address/paths require reloading the CLI configuration.

The credential issuer and externalgrpc server must bind the client identity to exactly the owning cluster and enforce its permitted pools/bounds. Checking a configuration's cluster ID and parsing its certificate do not prove server-side isolation. Certificate issuance, server authorization and real transport/provider validation remain prerequisites; no provider-account credentials are copied into the cluster by this installer.

The controller runs on control planes with a dedicated non-system PriorityClass and narrowly enumerated RBAC. The image must include the assigned version and SHA-256 digest, and the autoscaler minor must match Kubernetes. The local-storage safety default is retained. Nodes are tainted but not cordoned before a removal (`--cordon-node-before-terminating=false`), so a worker that stays can't be left cordoned by the autoscaler.

Managed control planes fetch `GetAutoscalerPlan` at startup and every minute. Agents using `--autoscaler-config` skip this loop and do not advertise the `worker-removal` capability.

For prepaid clusters, Heracle sends `scale_down_protection`. The agent marks workers with `cluster-autoscaler.kubernetes.io/scale-down-disabled=true` so idle capacity stays available for the next spike. Scale-up stays enabled. Before renewal, Heracle can name specific workers for the autoscaler to evaluate. Workers with bound local or hostPath volumes stay protected even if no pods are using them. If a bound local volume has no identifiable node, the agent keeps all workers protected for that check. The agent protects the other workers first and then reads the nodes again. Its next poll sends the removal request ID with the names of all nodes that have the annotation, whatever their labels. Heracle allows no removal while a worker is missing from that list, for example one whose labels are wrong. Heracle must enforce the removal window and eligible workers independently, including during startup and failed refreshes.

When the window closes, Heracle sends protection with no exceptions. It can request cleanup of autoscaler deletion taints once draining is safe to rule out. An absent protection policy restores hourly scale-down with the existing ten-minute windows. The agent removes only its own protection and preserves customer exclusions. Controller-only refreshes leave existing headroom workloads alone.

Reference: [upstream externalgrpc configuration for cluster-autoscaler 1.36.2](https://github.com/kubernetes/autoscaler/blob/cluster-autoscaler-1.36.2/cluster-autoscaler/cloudprovider/externalgrpc/README.md).

## Explicit headroom

Each pool can request `headroom_pods`, `headroom_cpu_millis` and `headroom_memory_mib` in the cluster spec. They are persisted by Heracle and carried into the existing node plan. The defaults are zero: there is no implicit capacity reservation. Positive headroom requires an autoscaled pool (`max > min`), positive CPU/memory requests, both scaling components in the assignment and at most 1000 placeholder pods. Pool names used by this installer must be DNS labels.

For example, one headroom pod with 1000 CPU millis and 1024 MiB memory reserves one CPU and one GiB on a worker in that pool. The declared reserve must fit the pool's node template; customer plan/budget checks and actual scale requests belong to core and the BRI-789 backend, not this installer.

Headroom uses the assigned bundled pause image or a version/digest-pinned image. Its PriorityClass is -1 with `preemptionPolicy: Never`: headroom never preempts an application. Normal higher-priority workloads can preempt the reserve; the upstream autoscaler can then request replacement capacity. This behavior still needs live validation. The worker role and pool label constrain placement, and service-account token mounting is disabled.

When headroom is reduced to zero or a pool disappears, apply removes only obsolete installer-owned headroom Deployments. It does not delete nodes or end billing. With zero reserves, readiness refers to the observed versioned policy and PriorityClass, and no placeholder Deployment is expected.

## Observation and limits

Before reporting component readiness, the manager reads back the assigned namespace, policy, RBAC, Secret, priorities and Deployments. It compares desired fields, image pins and credential checksum; requires current Deployment generations/replica counts; and checks matching Running/Ready pods on Ready nodes. Missing resources, changed resources, stale rollouts, old credential checksums and obsolete headroom Deployments prevent success. Observation does not apply or repair resources; the existing assignment/report path surfaces failure. Active headroom reserves must be ready too.

The reported version/image come from the observed managed policy after verifying its resources, rather than treating a successful apply command as readiness. Controller readiness is not proof that the externalgrpc backend can add/remove real machines or enforce limits. BRI-789's pending-pod scale-up, idle-node scale-down, PDB/DNS gates, payment refusal and outage drills remain required.

The executor can apply a newly assigned pin or a rollback pin and observe its rollout. Choosing a fleet subset, issuing upgrade/rollback operations and recording their durable progress in Heracle remain unfinished BRI-767 work. The new pool fields require coordinated pinned CLI/Heracle deployment. No automatic component selection by provider is added here.

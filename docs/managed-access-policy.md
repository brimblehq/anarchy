# Managed customer access policy (BRI-762 / BRI-755)

The existing control-plane agent runs the member-access reconciler alongside snapshot work. Policies are embedded in the CLI at `internal/nodeaccess/policy.json`; publication and the pinned CLI artifact determine the installed revision. It uses Kubernetes' built-in ValidatingAdmissionPolicy, not a new webhook engine.

Heracle enables continuous protection with CLUSTER_MANAGED_POLICY_ENABLED=true, independently of member downloads, Atlas and customer API endpoint configuration. One leased caretaker restores policies and member bindings about every thirty seconds on active clusters. Issuance has its own switch and always requires policy reconciliation. Failed reconciliation prevents credential issuance, records a safe error code on the cluster and emits a private Heracle warning when the report can be delivered. Node logs identify the failed stage without printing tokens. A missing/changed policy is reapplied; its whole spec is replaced so an attacker's unowned extra match condition cannot survive server-side apply. Issuance waits for the API server's policy type checking to catch up without warnings.

## Permissions

Kubernetes RBAC cannot subtract namespaces from a global grant. The member identity therefore receives:

- A limited global ClusterRole: node/PV reads, namespace management, CRD/admission-object management and RBAC object management subject to Kubernetes' built-in bind/escalation checks. No impersonate, bind or escalate verbs are granted.
- A namespace-scoped binding to the built-in admin role in existing customer namespaces. Newly created namespaces receive bindings on the next reconciliation tick.
- No namespace grant in any `kube-*` or `brimble-*` namespace, or `brimble` itself. This prevents ordinary reads of Brimble's Secrets as well as writes. Admission rejects member namespace mutations that would target these reserved names.

Node objects are read-only in this first version, including workers. It is not a blanket cluster-admin replacement: Helm charts requiring global privileges the member does not hold can require a reviewed managed add-on. Customers can manage their own admission objects; controllers must be installed in customer namespaces.

## Dedicated control planes

Managed RBAC names (`brimble-*`, `system:*`) and objects labelled as managed by Brimble are protected by a separate admission rule. Namespace and RBAC guards cover delegated customer ServiceAccounts too, so minting a token for a different ServiceAccount in a customer namespace does not bypass them.

The condition matches the existing installer: managed clusters with a worker pool (max > 0) have dedicated control-plane taints. The policy applies to Pods in customer namespaces regardless of who created them, covering controllers as well as direct API calls:

- No broad toleration or toleration of the control-plane taint keys.
- No direct nodeName on Pod creation, including worker node targeting in this first version.
- Only the default kube-scheduler may create Pod bindings in customer namespaces. Custom schedulers and manual binding are not supported in this version.
- Pod updates and ephemeral-container updates retain the toleration checks.

Brimble/kube namespace workloads are exempt so managed CSI, telemetry and DNS components can operate. Customer identities cannot deploy into those namespaces through their ordinary RBAC grants.

BYO and non-dedicated/shared-node clusters do not receive these scheduling restrictions. On a shared control-plane/worker machine, a privileged workload or host mount can expose that cluster's etcd, CA keys and node-held cluster credentials. On dedicated clusters, compromise of a worker similarly exposes that worker's credentials and node plugin tokens. Cluster-scoped storage grants and network boundaries must prevent these from reaching another customer's resources.

## Remaining isolation limits

Customers retain admission-object permissions for their tools. They can delete Brimble's API-managed admission policies until the caretaker restores them. A malicious or broken webhook can block repairs or alter requests affecting managed components, and normal reconciliation cannot make that a hard isolation guarantee. During such a gap, a determined customer may reach their own control plane and recover that cluster's privileged credentials. Never describe this implementation as preventing every route to control-plane root.

The local host still holds its administrator kubeconfig and cluster credentials; these are never returned by the member-download flow. Cross-cluster containment still requires the BRI-762 worst-case review of all node-held tokens, provider/network boundaries and storage scopes. That review and a decision on the residual admission-object risk are rollout prerequisites.

Before enablement, verify these rules on the pinned k3s version with normal workloads, privileged/broad-toleration DaemonSets, direct bindings, ephemeral containers, policy deletion/drift and managed-component reinstall. Verify that a member cannot read protected Secrets, grant itself global admin, modify Node objects or receive an overlong token. Live checks and policy approval have not been performed.

This is an implementation draft of the proposal in POLICY_AS_CODE.md. Release-catalog representation, external alert routing and full Kubernetes API audit integration remain follow-up work; the current repair mechanism ships with the pinned CLI and uses the existing agent connection.

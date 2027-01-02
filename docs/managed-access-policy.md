# Managed customer access policy (BRI-762 / BRI-755)

The existing control-plane agent runs the member-access reconciler alongside snapshot work. Policies are embedded in the CLI at `internal/nodeaccess/policy.json`; publication and the pinned CLI artifact determine the installed revision. It uses Kubernetes' built-in ValidatingAdmissionPolicy, not a new webhook engine.

Heracle enables continuous protection with CLUSTER_MANAGED_POLICY_ENABLED=true, independently of member downloads, Atlas and customer API endpoint configuration. One leased caretaker restores policies and member bindings about every thirty seconds on active clusters. Issuance has its own switch and always requires policy reconciliation. Failed reconciliation prevents credential issuance, records a safe error code on the cluster and emits a private Heracle warning when the report can be delivered. Node logs identify the failed stage without printing tokens. A missing/changed policy is reapplied; its whole spec is replaced so an attacker's unowned extra match condition cannot survive server-side apply. Issuance waits for the API server's policy type checking to catch up without warnings.

## Default: policies loaded from files; fallback: API copies

On Kubernetes 1.36 and later, `brimble node install` also writes the same policies to every control plane's disk, and the API server loads them through manifest-based admission control (KEP-5793). These copies cannot be seen, edited or deleted through the Kubernetes API, by anyone. This is the default protection.

- Files: `/var/lib/rancher/k3s/server/brimble-admission-policies/brimble-policies.json` (one `v1` List, so a reload swaps every policy and binding together) and `/var/lib/rancher/k3s/server/brimble-admission-config.json` (the `AdmissionConfiguration`, outside the loaded directory). Both are written before k3s starts or restarts; an API server pointed at a missing or invalid policy file does not start.
- Names end in `.static.k8s.io`, as Kubernetes requires. Bindings point only at policies in the same file. No `paramKind` or `paramRef`.
- Flags: `admission-control-config-file` on every control plane. On 1.36 only, `feature-gates=ManifestBasedAdmissionControlConfig=true`, because the gate is alpha and off there. From 1.37 it is on by default and the flag is not passed, since passing a gate after Kubernetes removes it stops the API server. Recheck this on every Kubernetes version bump.
- One extra rule exists only as a file: customers cannot create, change or delete admission objects named `brimble-*`. That keeps the API-created fallback copies intact; an API-created version of this rule could simply be deleted first.
- The API server reloads changed policy files by itself. Only a change to the config file restarts k3s.
- Provider-agnostic: the installer runs the same way on Nobus, Pantech, BYO and lab machines. Providers are not involved.

The API-created copies and the thirty-second caretaker described above stay in place as the fallback, unchanged. They protect clusters on Kubernetes older than 1.36, clusters installed before this change until their control planes are reinstalled, and any control plane where the files are not loaded. Both copies enforce the same rules, so running both is harmless.

On BYO the customer has root on the machine and can change the files, as they could already read the administrator kubeconfig. There the files guard against mistakes; they are not a security boundary.

## Permissions

Kubernetes RBAC cannot subtract namespaces from a global grant. The member identity therefore receives:

- A limited global ClusterRole: reads of workloads, Services, events, nodes and volumes in every namespace (never Secrets, ConfigMaps, logs or exec), namespace management, CRD/admission-object management and RBAC object management subject to Kubernetes' built-in bind/escalation checks. No impersonate, bind or escalate verbs are granted.
- A namespace-scoped binding to the built-in admin role in existing customer namespaces. Newly created namespaces receive bindings on the next reconciliation tick.
- No namespace grant in any `kube-*` or `brimble-*` namespace, or `brimble` itself. This prevents ordinary reads of Brimble's Secrets as well as writes. Admission rejects member namespace mutations that would target these reserved names.

This narrow role applies where the customer-operators switch is off or a control plane has not proven its protection. Everywhere else admins hold the wide role described under "Customer operators".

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

## Customer network rules

Every control plane writes `/var/lib/rancher/k3s/server/manifests/brimble-network-guardrails.yaml`, which k3s applies. It holds three `CiliumClusterwideNetworkPolicy` objects for pods outside `kube-system`, `kube-public`, `kube-node-lease`, `brimble-system` and `brimble-access`:

- `brimble-guard-metadata` denies egress to `169.254.169.254/32`, where providers serve first-boot data (which holds the node's credential).
- `brimble-guard-node-ports` denies egress to every node (`host`, `remote-node`) on TCP 2379-2380 (etcd) and 10443 (load-balancer listener).
- `brimble-allow-dns` allows egress to `kube-dns` on port 53, so a customer deny-all policy cannot break DNS.

All three set `enableDefaultDeny` to false for both directions: selecting a pod adds only that rule and never switches the pod to deny-by-default. A Cilium deny wins over any allow, so customer policies cannot reopen the ports. The Kubernetes API (6443, reached through the `kubernetes` Service and matched after translation) and the kubelet (10250) stay open.

The file-loaded and API-copy policy `brimble-network-guardrails` stops customer identities creating, changing or deleting `CiliumClusterwideNetworkPolicy` objects named `brimble-*` and any `*.cilium.io` CustomResourceDefinition (deleting the CRD would remove every cluster-wide policy).

Limit: pods with `hostNetwork` are the node and are not covered; customers who run them already have root on their workers.

`brimble node verify-network --guardrails` proves the rules from a disposable customer namespace. Each blocked target is first reached from a host-network pod on a control plane; a target the node itself cannot reach is reported as not proven (etcd must always be reachable). It also checks that the Kubernetes API still works, then that DNS survives a customer deny-all egress policy whose enforcement is proven first. The image needs BusyBox `nc` with `-z` and `nslookup`. Not yet run on a real cluster.

## Customer webhooks, admission policies, CRDs and Services

Customers keep admission webhooks and admission policies for their own tools (cert-manager, Istio, Kyverno), but those may not reach Brimble. Without this, a customer mutating webhook on Pods in all namespaces could add a privileged container to Cilium's pods in `kube-system`; those pods are exempt from Brimble's rules and run on control planes, so the customer would be root on every control plane. A webhook on Secrets would also read every Secret Brimble's components write.

Most charts leave these fields out, so on control planes installed or upgraded by this version the API server first adds them itself: a file-loaded `MutatingAdmissionPolicy` appends the missing `NotIn` expression and sets the scope, keeping what the customer wrote. The two rules below then check the result, so nothing depends on the automatic step being right. Older control planes only refuse.

Two file-loaded rules check every customer create or update of a webhook configuration (`brimble-webhook-scope`) or admission policy (`brimble-admission-policy-scope`). Every webhook, and every policy, must:
- have a `namespaceSelector` that keeps out every Brimble namespace (`kube-system`, `kube-public`, `kube-node-lease`, `brimble-system`, `brimble-access`, `brimble-addons`, `brimble-cert-manager`): a `kubernetes.io/metadata.name` `NotIn` listing all of them, or `In` / `matchLabels` naming none of them;
- set `scope: Namespaced` on any rule for the core, RBAC, CRD, admission, certificate, authentication, authorization, storage, scheduling, flow control, API registration, Cilium or k3s API groups, or `*`. Cluster-scoped objects (Nodes, PersistentVolumes, CSRs, TokenReviews, cluster roles) have no namespace, so the selector alone does not keep webhooks away from them. Rules for other groups, such as `cert-manager.io`, are unchanged.

The refusal message says what to add. These rules exist only as file-loaded policies: the API server never runs API-created policies on admission objects. Deletes are not checked. Rules for webhooks that already exist apply at their next update; until then an existing broad webhook still reaches Brimble's namespaces (see limits below).

`brimble-managed-crds` (file-loaded and API copy) stops customers creating, changing or deleting CRDs in `cilium.io` (and its subgroups), `helm.cattle.io`, `k3s.cattle.io` and `snapshot.storage.k8s.io`, plus `*.brimble.app`, or any CRD labelled `app.kubernetes.io/managed-by: brimble`. Updates and deletes are judged on the stored object, so dropping the label in the same request does not help. Customers keep full rights on their own CRDs.

`brimble-managed-rbac` now also protects the built-in roles labelled `kubernetes.io/bootstrapping: rbac-defaults` (`admin`, `edit`, `view`, `cluster-admin`), which customers could otherwise delete or shrink.

`brimble-service-external-ips` refuses Services that set `spec.externalIPs` (CVE-2020-8554: any IP, including another tenant's, could be hijacked inside the cluster). Use a LoadBalancer Service instead.

`brimble-load-balancer-services` refuses a LoadBalancer Service with `externalTrafficPolicy: Local`. Only the nodes that run its pods would answer, and the load balancer doesn't know which ones they are, so it would get an address that never answers.

With the narrow role, customers hold no rights to create CertificateSigningRequests or to impersonate users outside their own namespaces. The wide role grants both, and the deny gate refuses the dangerous part: approving or signing for `kubernetes.io/*` signers, and impersonating platform identities.

## Customer operators

Installing Argo CD, KEDA or External Secrets means creating cluster roles with permissions the narrow role does not hold, and Kubernetes lets nobody grant what they do not hold. So the wide role allows everything, and two layers on every control plane take the platform's part back:

- **The deny gate** (`internal/nodegate`) judges who does what to which object. It is an authorization webhook the API server asks before RBAC. The rules are CEL conditions in the API server's own authorization file; a request that matches one is sent to `brimble-gate`, a small service on the same machine that always answers "denied" with a reason. Everything else never leaves the API server. If the service is down, matching requests are still denied.
- **The file-loaded admission rules** judge what is inside an object, which the gate cannot see.

A customer is anyone who is not a Kubernetes or Brimble component, including users reached by impersonation.

The gate refuses customers: changes, exec, logs, port-forwarding, tokens and Secret reads in protected namespaces (port-forwarding to the Headlamp add-on in `brimble-addons` is the one exception); changes to nodes; approving or signing certificates for `kubernetes.io/*` signers; impersonating platform identities; changes to k3s, Helm controller, flow control and Cilium objects (except `CiliumNetworkPolicy`); volume attachments; Service status; Pod bindings; and the API server's debug and log paths.

The added admission rules refuse: changing or deleting cluster objects that Brimble, k3s or Helm installed from a protected namespace; PersistentVolumes that are not CSI or NFS; `local-path` StorageClasses with parameters; APIServices for Kubernetes or Brimble groups; RoleBindings in `kube-system` other than to `extension-apiserver-authentication-reader`; bindings anywhere that name platform subjects; ClusterIssuers with `serviceAccountRef` under `spec.vault.auth`; and any change to the `kubernetes` Service, Endpoints or EndpointSlices in `default`.

Platform subjects (`brimble-binding-subjects`) are service accounts in `brimble`, `brimble-*` and `kube-*` namespaces, `system:*` users and groups, and k3s's cloud controller. Two are allowed: the group `system:serviceaccounts:<namespace>` of a customer namespace, and the account `kube-system/horizontal-pod-autoscaler`, which KEDA's chart binds to its metrics role.

### When the wide role is given

Heracle's `CLUSTER_CUSTOMER_OPERATORS_ENABLED` is on by default. While it is on, the caretaker asks every control plane, by its own address, two questions as a customer that does not exist: may I read a Secret in `kube-system`, and may I take over a `k8s.io` API group (a dry run). Only when all of them refuse both does it write the wide role. Anything else means the narrow role, also on a cluster that already had the wide one: a control plane that does not refuse, is down, or gives an answer the caretaker does not understand. The wide role comes back by itself once every control plane passes again. The report tells heracle which role is in place.

- New managed clusters on Kubernetes 1.36 or later get the gate even while the switch is off. Existing ones get it at their next Kubernetes upgrade, because it needs an API server restart. Bring-your-own clusters never do.
- Turning the switch off stops new grants. It does not remove operators already installed or the roles they hold, so keep the gate on any cluster that ever had the wide role, and do not add control planes to it with an older CLI.
- The rules are refreshed when a newer agent starts. The API server reloads them, and keeps the old ones if the new file is invalid.

### What still does not work

- Charts that use `kube-system`, such as cert-manager's leader election and kube-prometheus-stack's control-plane Services, need those values changed.
- cert-manager Issuers that log in to Vault with `serviceAccountRef` don't work. Use a Secret instead.
- Charts that bind roles to `system:authenticated` or `system:unauthenticated` need those bindings turned off.
- Tools that label or taint nodes, need the host (privileged, `hostPath`, host network), or read system pod logs are refused.

### What it does not protect

- Operators may list Secrets in all namespaces at once, and that list includes `brimble-system`, `brimble-cert-manager` and `kube-system`. Kubernetes cannot filter a list, and External Secrets and cert-manager need it. The cloud provider's own key is never in the cluster. What the list exposes belongs to this one cluster: the autoscaler key (limited to this cluster's own pools), the storage key (checked per cluster), telemetry write tokens, the egress webhook key, cert-manager's account key, node password hashes, and k3s' serving key. That last one could imitate the API server, which is why nobody may change the addresses behind the `kubernetes` Service.
- The API server's Service proxy can be pointed at addresses inside the cluster network through a customer's own EndpointSlice.

`internal/ruletest` runs every rule through CEL, as customer and as platform. None of this has run on a real API server yet.

## Remaining isolation limits

Customers retain admission-object permissions for their tools. Where the file-loaded policies are active, customers cannot remove Brimble's policies, and webhooks are not called on admission objects, so they cannot block policy changes. Where only the fallback runs, customers can delete Brimble's API-managed policies until the caretaker restores them. Where the file-loaded policies are active, new or updated customer webhooks and admission policies cannot reach Brimble's namespaces or cluster-scoped objects. A customer webhook created before these rules, or created where only the fallback runs, can still alter or block requests affecting managed components (for example Pods in `brimble-*` namespaces) until it is changed or removed; finding and reporting such webhooks is follow-up work. Never describe this implementation as preventing every route to control-plane root.

The local host still holds its administrator kubeconfig and cluster credentials; these are never returned by the member-download flow. Cross-cluster containment still requires the BRI-762 worst-case review of all node-held tokens, provider/network boundaries and storage scopes. That review and a decision on the residual admission-object risk are rollout prerequisites.

Before enablement, verify on a real k3s 1.36 control plane that the API server starts with the file-loaded policies (and that k3s does not already pass its own `admission-control-config-file`), that `apiserver_manifest_admission_config_controller_last_config_info` shows the same hash on every control plane, that a member cannot delete or edit `brimble-*` admission objects, and that the `matchConditions` behave the same as the API copies. Also verify these rules on the pinned k3s version with normal workloads, privileged/broad-toleration DaemonSets, direct bindings, ephemeral containers, policy deletion/drift and managed-component reinstall. Verify that a member cannot read protected Secrets, grant itself global admin, modify Node objects or receive an overlong token. Live checks and policy approval have not been performed.

This is an implementation draft of the proposal in POLICY_AS_CODE.md. Release-catalog representation, external alert routing and full Kubernetes API audit integration remain follow-up work; the current repair mechanism ships with the pinned CLI and uses the existing agent connection.

## Customer workload host isolation

Control planes configure the built-in PodSecurity admission plugin with Baseline
enforcement, warning and audit defaults at the installed API server's latest
policy version. Only the five existing Brimble/Kubernetes system namespaces are
exempt. There are no user, controller or RuntimeClass exemptions.
PodSecurity is enabled by default, so no `enable-admission-plugins` flag is
passed: k3s would replace its own value, which turns on NodeRestriction, with
ours.

The file-loaded and API fallback policies also refuse host namespaces, hostPath
volumes, privileged containers, non-default proc mounts, Windows host processes,
and capabilities outside the Baseline allowlist in customer pods. They inspect
regular, init and ephemeral containers, regardless of the requesting identity.
This guard also covers namespaces that previously carried a privileged label.
Customers cannot set a namespace enforcement label below Baseline or pin an
older enforcement version. Namespace labels are not used to decide exemptions.

These checks cover new pods and admission updates; they do not evict existing
pods. Existing clusters need an updated agent, installation reconciliation and
a controlled control-plane restart to load the PodSecurity configuration.
Inventory existing host-access workloads before rollout and remove or replace
them through a deliberate operator action. API-only fallback policies retain
the previously documented removal window on older Kubernetes versions.

## Member access levels

The agent advertises scoped_roles and only binds valid admin, deploy and view leases. Admin receives the managed customer ClusterRole and namespace admin; deploy receives namespace edit; view receives namespace view. Deploy and view also get `brimble-customer-read`: list namespaces, storage classes, snapshot classes, ingress classes, priority classes and cluster issuers. `brimble-customer-add-ons-edit` and `brimble-customer-add-ons-view` add VolumeSnapshot, CiliumNetworkPolicy and Traefik objects to the built-in roles. Cilium's Secret sync is off, so a policy that names a Secret (TLS interception, header values) does not work: with it on, a customer policy could read any Secret in the cluster. Protected namespaces are omitted. Each request receives an individual ServiceAccount. Expired and revoked account identities are removed before applying new bindings, which invalidates bound tokens once Kubernetes processes the deletion. The native token expiry remains the fallback when reconciliation is unavailable.

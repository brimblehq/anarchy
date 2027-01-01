# Worker pool agent support

Registration advertises pool-management support. Heracle requires it before handing out changed-pool installation work, and probes the control-plane maintenance executor before Core changes VM capacity. A real release and first-boot version pin must be published separately; no existing release was modified by this source.

The existing node worker executes two additional phases over its normal outbound agent connection:

- `pool-drain`: validate worker identity, retain a healthy DNS replica elsewhere, cordon with UID/resourceVersion tests, block application hostPath/local-PV loss, run normal non-force Kubernetes drain and wait for volume attachments to disappear. Keep the cordoned Node until the VM is removed.
- `pool-configure`: apply/read back custom labels/taints on target workers and delete removed workers' Kubernetes Nodes with UID preconditions after Core confirms VM removal. Metadata replay is idempotent and preserves unrelated labels/taints.

## Bring-your-own servers

Registration also reports `byo_detach_supported`. A bring-your-own plan holds exactly one action, always a removal. The server is identified by its hostname, the cluster, role and pool labels, and its overlay address as the Node's InternalIP, because it has no provider id. The kubelet sets all of these when it creates the Node, so a server that never finished joining has them too. If someone removed the labels, the removal is refused; deleting that Node with kubectl lets a dead server's removal continue.

- Healthy worker: `pool-drain` needs a Ready Node. `detach-byo-worker` then stops and disables k3s on the server, ends the containers that k3s leaves running, and `pool-configure` deletes the Node.
- Worker whose install failed before the k3s service was written: `detach-byo-worker` succeeds once systemd confirms that there is no such service. Every other problem is reported as a failure, and Heracle asks again.
- Dead server (`lost`): `pool-drain` accepts a missing Node, refuses a Ready one, and otherwise cordons it and frees its pods and volumes. `abandon_local_data` skips only the refusal about local persistent volumes. It is refused without `lost`, and volume attachments still block.
- Local volumes: a claimed `local` or `hostPath` PersistentVolume whose node affinity names the server blocks its removal, also when no pod uses it. A `hostPath` volume without a node affinity doesn't say where its data is, so it only blocks while a pod on the server uses it. The same checks apply to managed workers. If the Node has disappeared, the agent still checks bound volumes against the worker name.
- Control plane: only when it is dead. Its etcd member must not answer, and the others must be a healthy majority. `pool-configure` removes the member before the Node, and also works without an earlier drain, for a control plane that died while it was joining.
- `pool-configure` refuses a Ready control plane, and a Ready worker that is no longer cordoned. A Node that is not Ready can go without a cordon.

Initial worker K3s configuration includes assigned custom labels and NoSchedule/PreferNoSchedule taints before registration. The existing server/worker token separation remains. Maintenance plans contain no join token, provider credential or admin kubeconfig export.

A PDB, unmanaged Pod, application local data, DNS shortage or lingering attachment blocks removal; the agent does not bypass these conditions. Blocked workers remain cordoned while the operator/customer resolves the blocker. Kubernetes metadata survives ordinary restarts through the Node object; continuous repair of customer changes or manually recreated Nodes is outside this slice.

New regression source covers identity mismatch, blocked drain/attachments, the VM-before-Node deletion barrier, safe drain flags and metadata replay. It has not been executed under the standing tests/build/typecheck/lint pause. Real Kubernetes/Cilium/CSI and provider acceptance remain required.

# Worker pool agent support

Registration advertises pool-management support. Heracle requires it before handing out changed-pool installation work, and probes the control-plane maintenance executor before Core changes VM capacity. A real release and first-boot version pin must be published separately; no existing release was modified by this source.

The existing node worker executes two additional phases over its normal outbound agent connection:

- `pool-drain`: validate worker identity, retain a healthy DNS replica elsewhere, cordon with UID/resourceVersion tests, block application hostPath/local-PV loss, run normal non-force Kubernetes drain and wait for volume attachments to disappear. Keep the cordoned Node until the VM is removed.
- `pool-configure`: apply/read back custom labels/taints on target workers and delete removed workers' Kubernetes Nodes with UID preconditions after Core confirms VM removal. Metadata replay is idempotent and preserves unrelated labels/taints.

Initial worker K3s configuration includes assigned custom labels and NoSchedule/PreferNoSchedule taints before registration. The existing server/worker token separation remains. Maintenance plans contain no join token, provider credential or admin kubeconfig export.

A PDB, unmanaged Pod, application local data, DNS shortage or lingering attachment blocks removal; the agent does not bypass these conditions. Blocked workers remain cordoned while the operator/customer resolves the blocker. Kubernetes metadata survives ordinary restarts through the Node object; continuous repair of customer changes or manually recreated Nodes is outside this slice.

New regression source covers identity mismatch, blocked drain/attachments, the VM-before-Node deletion barrier, safe drain flags and metadata replay. It has not been executed under the standing tests/build/typecheck/lint pause. Real Kubernetes/Cilium/CSI and provider acceptance remain required.

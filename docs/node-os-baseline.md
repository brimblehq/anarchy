# Managed node OS baseline v1 (BRI-743)

This is a source implementation, not provider qualification or a completed production rollout. Focused offline checks were authorized on 2026-12-15. Linux fixture tests cover application and retry without changing a real host; provider acceptance remains pending. The baseline uses a stock Ubuntu image plus the versioned first-boot program in internal/nodebaseline; it does not introduce a per-provider image factory.

## Profile and admission

Managed policy v1 selects Ubuntu 24.04 on amd64/arm64 with an Ubuntu vendor 6.x kernel at least 6.8. This is an admission requirement, not proof that every matching kernel/provider image is supported. Core continues to request its Ubuntu2404 image selector; each existing provider adapter resolves the real image. No provider image ID or qualified kernel result is invented here. Qualify and record actual image IDs, kernel/package versions, architecture, cloud-init/provider identity and storage behavior for every advertised provider/location before production acceptance. Bare metal needs the same real inventory-backed cloud-init identity path and its own boot acceptance.

Core writes a private /etc/brimble/os-baseline.json, creates the locked-password brimble-admin account with the generated Brimble SSH key and sudo capability, and records that administrative username in the machine intent. CLUSTER_NODE_MANAGEMENT_CIDRS is a required JSON list of restricted IPv4/IPv6 networks; /0 and malformed sources fail admission before paid machine creation. This is required configuration, not a baseline enable switch. API/proxy and Service-edge sources come from the existing trusted placement and edge configuration. The public request does not choose administrative accounts or keys.

First boot downloads the already-pinned CLI, runs brimble node baseline --apply and only then starts the node agent. Use a CLI release containing this command before deploying Core's new first-boot template. The new node and Kubernetes services require brimble-node-baseline.service; its boot action verifies policy and restores the owned kernel/firewall settings before they start. Existing agent startup verifies any supplied managed profile. A legacy installed node without a profile is observed as LegacyUnmanaged; it is not silently hardened. Plan a reviewed replacement or maintenance migration for existing nodes, rather than deleting a drift record to bypass verification.

## Managed application

The engine checks OS/kernel/architecture, a real cloud-init instance ID, confirmed inactive/failed Kubernetes and agent services (state-query failures and transitioning services are refused), the management account and the exact expected authorized key. It rejects unsafe/conflicting files, takes a private advisory lock and records completion only after every step succeeds. Unmanaged policy-rc.d/SSH/owned-file conflicts are explicit errors. Repeating a complete identical profile verifies it without reinstalling packages; a changed profile needs explicit migration. A partial fresh-node attempt resumes without claiming completion. Verification and diagnostic status reject a completion record from another cloud-init instance and mark an unsupported running OS/kernel as drift. Image/instance evidence is read, never fabricated.

The package set includes cloud-init as a required preinstalled image component and installs/verifies CA certificates, curl/tar, iptables, WireGuard tools, chrony, kernel module tools, ext/XFS tools, util-linux, OpenSSH and sudo. Required overlay/br_netfilter/WireGuard modules are loaded and persisted; IPv4 forwarding is configured without globally replacing network settings. Swap is disabled on managed boot. Only identified Avahi/CUPS services and sockets are disabled if present; storage/network services are not guessed to be unnecessary. Chrony owns time synchronization and must synchronize before completion.

SSH is restricted only after confirming the Brimble account/key and administrative access. The owned drop-in requires public-key authentication, disables password/interactive and root SSH, limits login to brimble-admin and disables external authorized-key commands/user CAs. Syntax and effective settings are checked for the management sources before starting/reloading SSH. A failed validation restores the prior drop-in. This is not proof of successful remote SSH: validate that separately before accepting an image or relying on it for recovery.

## Firewall compatibility

The owned BRIMBLE-HOST INPUT chain drops unapproved new public ingress, permits established/related and loopback traffic, retains required DHCP/ICMP/IPv6 discovery, and restricts TCP 22 to configured management CIDRs before cluster-interface returns. Only servers get configured public TCP 6443 sources. UDP 51820 remains available for authenticated WireGuard ciphertext; the existing provider rules retain their peer-source restrictions. No claim of a new full peer-CIDR host filter is made here.

The baseline reuses BRIMBLE-LB for TCP 10443; it initializes a missing chain with trusted sources and a final drop, and preserves an existing reconciler-owned chain. The WireGuard/Service reconciler inserts its INPUT jumps below an existing host guard, preserving the management restriction while continuing dynamic edge-source updates. WireGuard/Cilium interface traffic returns to their established chains/policies; OUTPUT and FORWARD and global firewall tables are not flushed. IPv4 and available IPv6 families are handled. Direct public NodePort access is not opened by this profile; managed Service exposure uses the existing edge path. Actual Cilium/BPF, provider firewall, DNS/API and Service connectivity still need Linux acceptance.

## Package and reboot policy

Automatic service-restarting package upgrades and automatic reboot are disabled for managed nodes. The profile masks the apt upgrade timer/service, stops only the timer, and waits for any already-running upgrade to finish instead of killing dpkg. Package-list refresh stays separate. The owned apt policy disables unattended upgrade/reboot; needrestart is configured for listing, and policy-rc.d refuses automatic package-driven service restarts. Initial package setup uses NEEDRESTART_SUSPEND=1. No blanket clearing of unrelated apt hooks or firewall managers is performed.

This implements the maintenance policy and observability boundary, not the Phase 3 patch scheduler. Until that controller exists, Brimble must own scheduled manual maintenance: choose a window and canary, honor workload disruption budgets and etcd quorum, drain/stop the chosen node, apply approved patches with restart suppression, explicitly restart required services/reboot, and verify networking/storage/readiness before proceeding. Never reboot all control planes together. Do not treat disabled unattended updates as permission to leave security patches unapplied indefinitely.

applied.json records profile/config hash, owned-file hashes, actual kernel, package versions, cloud-init instance ID and completion time. Agent health samples report baseline version/status, OS/kernel/architecture/instance ID, patch-policy ownership and optional reboot-required state. Recorded means installation evidence and matching owned files, not remote attestation or complete live firewall compliance. Missing/failed evidence remains unknown, legacy/BYO state is explicit, and an absent reboot marker remains a known false value. Core returns this under hostHealth.osBaseline on fresh samples.

## Commands and BYO

- brimble node baseline --profile: print the embedded versioned policy without inspecting a host.
- brimble node baseline: read-only diagnostic report.
- brimble node baseline --bring-your-own: read-only customer-host OS, effective SSH, automatic-upgrade and clock observations.
- brimble node baseline --apply: root/Linux managed first-boot application using the trusted fixed profile path.
- brimble node baseline --verify: managed drift/effective-SSH verification without repairs.
- brimble node baseline --boot: managed boot verification plus owned kernel/swap/firewall restoration.

BYO installation does not create the administrative account, apply this profile, replace keys, change customer SSH, disable package upgrades or adopt unrelated firewall policy. Mandatory Kubernetes networking still uses its existing owned chains. Existing preflight accepts Ubuntu 22.04/24.04, Linux amd64/arm64 and kernel >=5.10, plus its current resource/time/network checks. These are compatibility checks, not a tested guarantee for every newer kernel. Unsupported or unknown combinations need qualification/remediation. Do not silently narrow the existing BYO gate to the new managed policy.

## Required acceptance

Regression sources cover restricted admission, role/family firewall separation and jump ordering, BYO read-only behavior, owned-file conflicts and incomplete completion records. Focused Windows race checks and Linux temporary-host fixtures now run locally; the Linux fixtures use fake command execution, not a booted provider node. Still required: fresh boot per provider/architecture, actual image/cloud-init/provider/kubelet ID agreement, SSH allow/deny and lockout recovery, WireGuard/Cilium/API/Service and storage traffic after hardening, partial setup/reboot recovery, package/restart behavior, IPv6 behavior, and maintained canary patch/reboot procedures. No real image was provisioned or downloaded, no local OS/packages/firewall were changed, and no baseline was deployed by writing this source.

Policy references: [Ubuntu automatic updates](https://ubuntu.com/server/docs/how-to/software/automatic-updates/) and [OpenSSH configuration semantics](https://man.openbsd.org/sshd_config).

# Managed storage, resize and snapshots

The storage executor runs only for managed clusters explicitly admitted with storage enabled. Core's `CLUSTER_STORAGE_ENABLED` defaults to false. Heracle supplies the driver, class, immutable destination binding, capability flags and separate controller/node broker credentials. The real Nobus API key stays in Heracle. Node broker tokens cannot call any storage API; node pods use a separate ServiceAccount with API-token automount disabled. Controller resizer permissions include pods get/list/watch.

The pinned CLI bundles `brimble-block-storage` chart 0.2.2 and runs approved pinned driver images. All seven base images require version tags and SHA-256 digests. Snapshots require two more pins: `storage-snapshotter` and `storage-snapshot-controller`. Secret data is applied separately through stdin and never enters Helm values. BYO and unselected component batches are excluded.

New managed storage installations disable k3s local-storage. The default managed class uses WaitForFirstConsumer and Delete. CSIDriver.fsGroupPolicy is File so kubelet can apply a pod-requested fsGroup. Non-root applications still need an appropriate pod securityContext.fsGroup. Controller CSI sidecars use --timeout=5m; the broker HTTP attempt is bounded at 110 seconds, below the unchanged two-minute driver HTTP client timeout. `allowVolumeExpansion` follows the admitted resize capability, default false. Readiness checks workloads, image pins, class configuration, Ready nodes and CSI native IDs against kubelet provider IDs. It does not create a volume.

The node driver reads its machine ID from cloud-init's `/run/cloud-init/instance-data.json`. Where that is not the ID the provider's API uses, the plan sets `provider_identity`, and the driver gets `/var/lib/rancher/brimble/machine-identity.json` at that path instead. Only machines whose plan requests this identity write the file at install and during recovery. Install plans carry just the identity flag. The broker tokens go only to the control plane installing components. Upgrade the agent before enabling a policy that requires this file.

Snapshot definitions are queried/installed only when snapshots are enabled. Existing definitions serving v1 are preserved; incompatible versions require an operator upgrade. Missing definitions use the three embedded unmodified external-snapshotter v8.0.1 CRDs, applied without force-conflicts and waited on until Established. `internal/nodestorage/crds/sources.json` records upstream sources and hashes; LICENSE is included. When snapshot capability is enabled, the chart also installs the snapshot-controller, CSI snapshotter sidecar and default VolumeSnapshotClass with Delete policy without unused request-secret references.

## Driver release gate

The hardened driver changes are local and planned for v0.2.0. They address ext/XFS expansion, snapshot source identity, raw block formatting, strict serial checks, observed detach/resize, safe read retries and diagnostics. Volume cloning remains unsupported and is rejected. Resize and snapshots remain disabled until the approved release is published, digest-pinned and accepted on real Nobus. Nobus must confirm the attachment limit; Heracle passes NOBUS_MAX_VOLUMES_PER_NODE through the assigned environment. No default is assumed.

Both driver workloads probe /healthz on port 9808 through a liveness sidecar. Controller sidecars use leader election; they no longer read or receive request Secrets that the driver ignores. The public rollout hash excludes token bytes. Rotating a token requires an explicit driver-pod restart after the Secret update.

TODO(BRI-761): deleting a Ready cluster must quiesce and remove owned storage after confirmed VM release once that deletion flow exists. This work currently cleans aborted creates only.

## User-run resize acceptance

Only after the upstream fix and a validated release is admitted with resize enabled, use an existing disposable PVC and its mounted test pod:

```sh
bash scripts/verify-storage-resize.sh storage-test data writer app /data 20
```

This enlarges the existing PVC to 20 GiB and can increase cost. The script checks exact PVC/container/mount selection, writes a marker, requests growth, waits for PVC and filesystem capacity, and verifies the marker checksum. It needs kubectl/jq locally and sh, sha256sum, df -B1, sync and rm in the container. The agent must not execute it.

## User-run snapshot and restore acceptance

Only after the upstream provenance/idempotency fix and snapshot capability enablement, write known data to an existing disposable PVC named `data` in `storage-test`. Set `CLASS` to the installed managed VolumeSnapshotClass name and run:

```sh
CLASS=brimble-block
cat <<EOF | kubectl apply -f -
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: data-test
  namespace: storage-test
spec:
  volumeSnapshotClassName: ${CLASS}
  source:
    persistentVolumeClaimName: data
EOF
kubectl -n storage-test wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/data-test --timeout=10m
kubectl -n storage-test get volumesnapshot data-test -o yaml
```

Create a new PVC with the same StorageClass, accessModes ReadWriteOnce and size at least the snapshot restoreSize, using this source:

```yaml
dataSource:
  apiGroup: snapshot.storage.k8s.io
  kind: VolumeSnapshot
  name: data-test
```

Mount it in a user-created test pod (WaitForFirstConsumer requires a consumer), verify its contents/checksum, delete that restored test workload/PVC, then delete the snapshot. Confirm its bound VolumeSnapshotContent and backend snapshot disappear. These operations allocate paid storage; the user performs them. Also verify a cross-cluster snapshot ID is denied by the broker.

The user must separately run claim provisioning, CSI sanity and fenced-node reattachment, verifying preserved bytes after the pod moves. No live Nobus, Helm/API-server, sidecar authorization, restore or filesystem expansion proof exists from this work. See Heracle's `docs/managed-storage.md` for regional broker configuration, durable create fencing, revocation and release prerequisites. No billing or BYO storage changes are included.

## Failed cluster cleanup and recovery

Failed clusters keep cleanup-only broker access. On a new aborted managed create, Heracle fences storage creation, releases VMs through Core, then cleans ledger-owned snapshots and volumes without needing running driver pods. Confirmation and operation/epoch fences guard deletion; unresolved in-flight or unknown creates stay pending for reconciliation. Historical orphans are not automatically discovered.

The broker now uses persisted opaque provider names and translates them back to CSI names in lists/responses. Lost-reply recovery works with omitted provider metadata in local tests; it does not assume Nobus preserves labels. Real Nobus acceptance remains outstanding. Deploy the matching updated Heracle/CLI with storage rollout off before any enablement; old local ledger rows need explicit reconciliation/migration.

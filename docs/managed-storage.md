# Managed storage, resize and snapshots

The storage executor runs only for managed clusters explicitly admitted with storage enabled. Core's `CLUSTER_STORAGE_ENABLED` defaults to false. Heracle supplies the driver, class, immutable destination binding, capability flags and separate controller/node broker credentials. The real Nobus API key stays in Heracle. Node broker tokens cannot call any storage API; node pods use a separate ServiceAccount with API-token automount disabled. Controller resizer permissions include pods get/list/watch.

The pinned CLI bundles `brimble-block-storage` chart 0.2.1 and runs unchanged upstream images. All seven base images require version tags and SHA-256 digests. Snapshots require two more pins: `storage-snapshotter` and `storage-snapshot-controller`. Secret data is applied separately through stdin and never enters Helm values. BYO and unselected component batches are excluded.

New managed storage installations disable k3s local-storage. The default managed class uses WaitForFirstConsumer and Delete. CSIDriver.fsGroupPolicy is File so kubelet can apply a pod-requested fsGroup. Non-root applications still need an appropriate pod securityContext.fsGroup. Controller CSI sidecars use --timeout=5m; the broker HTTP attempt is bounded at 110 seconds, below the unchanged two-minute driver HTTP client timeout. `allowVolumeExpansion` follows the admitted resize capability, default false. Readiness checks workloads, image pins, class/Secret references, Ready nodes and CSI native IDs against kubelet provider IDs. It does not create a volume.

Snapshot definitions are queried/installed only when snapshots are enabled. Existing definitions serving v1 are preserved; incompatible versions require an operator upgrade. Missing definitions use the three embedded unmodified external-snapshotter v8.0.1 CRDs, applied without force-conflicts and waited on until Established. `internal/nodestorage/crds/sources.json` records upstream sources and hashes; LICENSE is included. When snapshot capability is enabled, the chart also installs the snapshot-controller, CSI snapshotter sidecar and default VolumeSnapshotClass with Delete policy and Secret references.

## Upstream blockers

Do not enable resize or snapshots for the inspected driver at 8c18041. Ext-family expansion passes a mount directory to resize2fs, which requires a device. Restored CreateVolume responses omit ContentSource, so external-provisioner v5.0.1 rejects them. The driver also accepts an unreadable serial on the hinted device, formats raw-block volumes, omits a real node volume limit and hides diagnostic causes. These need upstream-owner fixes; this integration does not modify the driver. The broker mitigates API isolation, safe read retries, scoped list lookup and detach acknowledgement, but cannot repair filesystem/device logic.

## User-run resize acceptance

Only after the upstream fix and a validated release is admitted with resize enabled, use an existing disposable PVC and its mounted test pod:

```sh
bash scripts/verify-storage-resize.sh storage-test data writer app /data 20
```

This enlarges the existing PVC to 20 GiB and can increase cost. The script checks exact PVC/container/mount selection, writes a marker, requests growth, waits for PVC and filesystem capacity, and verifies the marker checksum. It needs kubectl/jq locally and sh, sha256sum, df -B1, sync and rm in the container. The agent must not execute it.

## User-run snapshot and restore acceptance

Only after the upstream provenance/idempotency fix and snapshot capability enablement, write known data to an existing disposable PVC named `data` in `storage-test`. Set `CLASS` to the installed managed VolumeSnapshotClass name and run:

```sh
CLASS=nobus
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

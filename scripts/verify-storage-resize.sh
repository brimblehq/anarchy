#!/usr/bin/env bash
# User-run acceptance only: this increases an existing Nobus volume and may increase provider cost.
set -euo pipefail

if [[ $# -ne 6 ]]; then
  echo "Usage: $0 NAMESPACE PVC POD CONTAINER MOUNT_PATH NEW_SIZE_GIB" >&2
  exit 2
fi
namespace=$1
claim=$2
pod=$3
container=$4
mount_path=$5
size_gib=$6
command -v jq >/dev/null || { echo "jq is required to verify the PVC mount" >&2; exit 2; }
[[ $size_gib =~ ^[1-9][0-9]{0,8}$ ]] || { echo "NEW_SIZE_GIB must be a positive integer" >&2; exit 2; }

current=$(kubectl -n "$namespace" get pvc "$claim" -o 'jsonpath={.spec.resources.requests.storage}')
[[ $current =~ ^([0-9]+)Gi$ ]] || { echo "This acceptance script requires a PVC requested in whole Gi" >&2; exit 2; }
(( size_gib > BASH_REMATCH[1] )) || { echo "Requested size must increase; shrinking is unsupported" >&2; exit 2; }
[[ $(kubectl -n "$namespace" get pvc "$claim" -o 'jsonpath={.status.phase}') == Bound ]] || { echo "PVC must already be Bound" >&2; exit 2; }
class=$(kubectl -n "$namespace" get pvc "$claim" -o 'jsonpath={.spec.storageClassName}')
[[ $(kubectl get storageclass "$class" -o 'jsonpath={.allowVolumeExpansion}') == true ]] || { echo "StorageClass does not permit resize" >&2; exit 2; }
[[ $(kubectl get storageclass "$class" -o 'jsonpath={.provisioner}') == block.csi.brimble.app ]] || { echo "Expected a Brimble block storage claim" >&2; exit 2; }

# Refuse to write the marker unless this exact container/path mounts this claim.
pod_json=$(kubectl -n "$namespace" get pod "$pod" -o json)
jq -e --arg claim "$claim" --arg container "$container" --arg path "$mount_path" '
  [.spec.volumes[] | select(.persistentVolumeClaim.claimName == $claim) | .name] as $names |
  any(.spec.containers[] | select(.name == $container) | .volumeMounts[]; .mountPath == $path and (.name as $name | $names | index($name) != null))
' <<< "$pod_json" >/dev/null || { echo "Container path does not mount this PVC" >&2; exit 2; }
marker="${mount_path%/}/.brimble-resize-check-$$"
# The remote shell expands $1 (the marker path), not this one.
# shellcheck disable=SC2016
kubectl -n "$namespace" exec "$pod" -c "$container" -- sh -c 'set -eu; printf "%s\n" brimble-resize-check > "$1"; sync' sh "$marker"
before=$(kubectl -n "$namespace" exec "$pod" -c "$container" -- sha256sum "$marker")
kubectl -n "$namespace" patch pvc "$claim" --type=merge -p "{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"${size_gib}Gi\"}}}}"
deadline=$((SECONDS + 600))
while (( SECONDS < deadline )); do
  capacity=$(kubectl -n "$namespace" get pvc "$claim" -o 'jsonpath={.status.capacity.storage}')
  bytes=$(kubectl -n "$namespace" exec "$pod" -c "$container" -- df -B1 "$mount_path" | awk 'NR==2 {print $2}')
  # Filesystem metadata uses some space; allow 5% overhead.
  if [[ $capacity == "${size_gib}Gi" && $bytes =~ ^[0-9]+$ ]] && (( bytes >= size_gib * 1073741824 * 95 / 100 )); then
    after=$(kubectl -n "$namespace" exec "$pod" -c "$container" -- sha256sum "$marker")
    [[ $before == "$after" ]] || { echo "Resize data-integrity check failed" >&2; exit 1; }
    kubectl -n "$namespace" exec "$pod" -c "$container" -- rm -- "$marker"
    echo "PVC and filesystem expanded; marker checksum preserved"
    exit 0
  fi
  sleep 5
done
echo "Resize did not finish within 10 minutes. Inspect PVC events and resizer/node logs; the marker remains for inspection." >&2
exit 1

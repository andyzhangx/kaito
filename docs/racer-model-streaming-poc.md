# KAITO + Racer Model Streaming POC

> Experimental branch: `poc/racer-model-streaming`. Validate it in a dedicated AKS test cluster first. The deployment steps below do not imply that image builds, AKS/GPU validation, or cold/warm cache acceptance testing have been completed.

Data path: ModelMirror writes to Azure Blob; metadata/config/listing still use the Azure SDK + Workload Identity; weight Range GET requests follow **vLLM → Model Streamer → `libkaito_racer_cache.so` → the Racer sidecar in the same Pod → node cache → Azure origin**. The entire model is not downloaded in advance, and failures do not trigger a transparent fallback to Azure.

## Step 1: Prepare the environment and model

- Kubernetes >= 1.30 with Linux amd64 GPU nodes, KAITO and Blob CSI installed, and OIDC issuer / Azure Workload Identity enabled.
- First validate the same safetensors model in `default` using the [ModelMirror + Streaming guide](../website/docs/model-mirror-streaming.md). Preserve the existing StorageClass, streaming identity, and controller installation configuration.
- The build machine needs Docker/buildx and permission to push to the image registry; the cluster needs corresponding pull permissions. The administrator installing Racer needs permission to create CRDs, ClusterRoles, webhooks, DaemonSets, ClusterCaches, and related resources.
- The Racer dataplane requires working `io_uring`, runs as privileged/root, and uses hostPath mounts for `/run/racer`, `/var/lib/racer/{identity,slabs}`, and `/dev`; the application sidecar also needs hostPath mounts. Grant these permissions only to these trusted workloads; **do not disable global security policies**.

```bash
# default is built in; do not recreate or delete it.
kubectl get namespace default
kubectl -n default get modelmirrors \
  -o custom-columns='NAME:.metadata.name,MODE:.spec.mode,MODEL:.spec.source.modelID,PHASE:.status.phase'
export MIRROR_NAME=YOUR_READY_MANAGED_MODEL_MIRROR
# Follow the same-named PVC to its bound PV; parse only the Managed Blob CSI path used by this branch.
# Python prints only account/container, not the full volumeHandle, which may contain secret references.
if ! STORAGE_NAMES=$(python3 - <<'PY_STORAGE'
import json, os, re, subprocess

def get(*args):
    return json.loads(subprocess.check_output(['kubectl', *args, '-o', 'json']))

name = os.environ['MIRROR_NAME']
mirror = get('-n', 'default', 'get', 'modelmirror', name)
assert mirror['spec'].get('mode', 'Managed') == 'Managed', 'A Managed mirror is required'
assert mirror['status'].get('phase') == 'Ready', 'Wait for the mirror to become Ready first'
assert mirror['spec']['source']['modelID'] == 'Qwen/Qwen3-Coder-30B-A3B-Instruct', 'Select the mirror for the Qwen model used in this test'
pvc = get('-n', 'default', 'get', 'pvc', name)
assert pvc['status'].get('phase') == 'Bound', 'PVC is not yet Bound'
pv_name = pvc['spec'].get('volumeName')
assert pv_name, 'PVC has no associated PV'
csi = get('get', 'pv', pv_name)['spec'].get('csi', {})
assert csi.get('driver') == 'blob.csi.azure.com', 'Azure Blob CSI is required'
parts = csi.get('volumeHandle', '').split('#')
assert len(parts) >= 3, 'volumeHandle format does not match the format supported by this branch'
account, container = parts[1:3]
assert re.fullmatch(r'[a-z0-9]{3,24}', account), 'account is missing or invalid'
assert re.fullmatch(r'[a-z0-9][a-z0-9-]{1,61}[a-z0-9]', container) and '--' not in container, 'container is missing or invalid'
print(account, container)
PY_STORAGE
); then
  echo 'Cannot resolve the storage location; stop and do not continue deploying Racer.' >&2
  exit 1
fi
read -r ACCOUNT CONTAINER <<< "$STORAGE_NAMES"
export ACCOUNT CONTAINER
export CACHE_NAME=kaito-model-cache
printf 'Racer origin: https://%s.blob.core.windows.net/%s\n' "$ACCOUNT" "$CONTAINER"
```

`ACCOUNT`/`CONTAINER` **do not mean you must create new storage resources**: the default StorageClass can provision them dynamically. Here, the storage location of the already-downloaded model is passed to the Racer origin and KAITO binding. Use `MODEL` in the output above to select a Ready Managed ModelMirror for the same model as the baseline Workspace. If no mirror exists yet, complete ordinary streaming first, without the Racer annotation. This resolution method matches this branch's [WI Blob provider](../internal/inference/modelstreaming/azure/wiblob.go); it does not support arbitrary CSI drivers or Static mirrors, and the location cannot be inferred solely from `volumeAttributes` or guessed from the PVC/model name. Use the actual account/container values printed here in the subsequent values. **Do not overwrite cached blob keys**: publish new versions using a new container or revision prefix. This provider ABI does not carry an ETag and cannot guarantee cache invalidation after overwrites.

## Step 2: Install Racer for the first time with dedicated NVMe on GPU nodes

This section is only for **test clusters where Racer is not already installed**, pinned to **Azure/unbounded v0.27.0** (commit `75d423e09cef984d02cbd7f7d80b0c9eb5150695`). It follows that tag's [Azure Blob installation guide](https://github.com/Azure/unbounded/blob/v0.27.0/docs/content/guides/azure-blob-cache.md), [node/disk reference](https://github.com/Azure/unbounded/blob/v0.27.0/docs/content/reference/racer.md), and [workload overrides](https://github.com/Azure/unbounded/blob/v0.27.0/docs/content/reference/workload-overrides.md). Follow this order: check the environment → install the operator → verify disks → restrict nodes → configure the origin identity → create the cache → validate. **Do not create the ClusterCache ahead of this sequence.**

### 2.1 Administration machine: Verify the target cluster and first-install prerequisites

Run the following administration commands in the same Linux amd64 Bash session. They require `kubectl`, `az`, `curl`, `python3`, and the `ACCOUNT`, `CONTAINER`, and `CACHE_NAME` exported in step 1. First fill in the actual AKS subscription, resource group, and name. Verify that the kube-context actually points to this AKS cluster, not merely one with a similar name:

```bash
set -euo pipefail
: "${ACCOUNT:?Complete step 1 first}" "${CONTAINER:?Complete step 1 first}" "${CACHE_NAME:?Complete step 1 first}"
export AKS_SUBSCRIPTION_ID=YOUR_AKS_SUBSCRIPTION_ID
export AKS_RESOURCE_GROUP=YOUR_AKS_RESOURCE_GROUP AKS_NAME=YOUR_AKS_NAME
kubectl config current-context
kubectl cluster-info
az account show --query '{subscription:id,tenant:tenantId}' -o yaml
az aks show --subscription "$AKS_SUBSCRIPTION_ID" -g "$AKS_RESOURCE_GROUP" -n "$AKS_NAME" \
  --query '{id:id,fqdn:fqdn,privateFqdn:privateFqdn,oidc:oidcIssuerProfile.issuerUrl,workloadIdentity:securityProfile.workloadIdentity.enabled}' -o yaml
kubectl get deployments,daemonsets -A
kubectl get crds -o name
kubectl get namespace unbounded-system --ignore-not-found
```

**Continue only after manual verification**: OIDC/Workload Identity must be enabled, with no Unbounded operator, Racer workloads, or `racer.unbounded-cloud.io` CRDs present. If an existing installation, leftover resources, or an `unbounded-system` namespace of unknown purpose is found, stop and review the current state; do not overwrite the installation. Also stop if a query fails because of permissions, networking, or other errors. `--ignore-not-found` permits only an explicit NotFound response; it does not mean all errors can be ignored.

### 2.2 Administration machine: Install the CLI and operator

The download is a **tar.gz** archive, not a standalone binary:

```bash
RACER_INSTALL_DIR=$(mktemp -d /tmp/racer-v027.XXXXXX)
mkdir -p "$HOME/.local/bin"
curl -fL -o "$RACER_INSTALL_DIR/plugin.tar.gz" \
  https://github.com/Azure/unbounded/releases/download/v0.27.0/kubectl-unbounded-linux-amd64.tar.gz
printf '%s  %s\n' \
  6e2e985b2eb634e68a0a9fd9fc0b7f514c562196921912874cb2538d36ca3931 \
  "$RACER_INSTALL_DIR/plugin.tar.gz" | sha256sum -c -
tar -xzf "$RACER_INSTALL_DIR/plugin.tar.gz" -C "$RACER_INSTALL_DIR"
install -m 0755 "$RACER_INSTALL_DIR/kubectl-unbounded" "$HOME/.local/bin/kubectl-unbounded"
export PATH="$HOME/.local/bin:$PATH"
kubectl unbounded version # Expected: 0.27.0, commit 75d423e09
kubectl unbounded install --namespace unbounded-system --timeout=5m
kubectl -n unbounded-system rollout status deployment/unbounded-operator --timeout=5m
kubectl wait --for=condition=Established crd/clustercaches.racer.unbounded-cloud.io --timeout=5m
```

Keep the operator in `unbounded-system` and the application in `default`. **It is normal for `daemonset/racer` not to exist yet**: it is deployed only after the first ClusterCache is created. The official images are `ghcr.io/azure/{unbounded-operator,racer,racer-object}:v0.27.0`. The [release BOM](https://github.com/Azure/unbounded/releases/download/v0.27.0/unbounded-release-bom-v0.27.0.json) digests have been checked against anonymously accessible GHCR manifests, and the CLI package has been checked against the official checksums (this does not mean cosign signature verification was performed). Private Racer source code is not required. The administration machine/cluster must be able to access GitHub/GHCR; in restricted networks, an administrator can mirror the same-version images to an accessible registry and use the CLI's `--image-registry`.

### 2.3 GPU node host: Verify the target NVMe devices

First verify the actual devices on the target GPU node; do not copy disk serial numbers from another node. **Racer raw-device storage overwrites disk contents. The owner must first confirm that every matching disk is dedicated to disposable cache data and approve its use**. Do not use disks occupied by the OS/ephemeral OS, kubelet, containerd, models, or PVs, and do not share the same raw disk with components such as local CSI.

Perform these read-only checks in the **host shell** on that GPU node:

```bash
ls -l /dev/disk/by-id/nvme-Microsoft_NVMe_Direct_Disk_*
DEVICE=/dev/disk/by-id/YOUR_VERIFIED_NVME_DISK_ID
readlink -f "$DEVICE" # Verify the actual device; do not assume it is /dev/nvme0n1
lsblk -o NAME,TYPE,SIZE,FSTYPE,MOUNTPOINTS "$DEVICE"
ls -l "/sys/class/block/$(basename "$(readlink -f "$DEVICE")")/holders"
swapon --show
```

An unmounted disk is not necessarily safe to overwrite. Confirm that there are no partitions, filesystem signatures, holders, swap, processes using the device, or other uses. v0.27.0 also requires the first and last 1 MiB of each device to be all zeroes. If this condition is not met, stop and obtain separate approval for cleanup; this section does not wipe disks. For the `<serial>` and `<serial>_1` aliases of the same device, select only the former. Verify every device matched by the regular expression below individually.

### 2.4 Administration machine: Set a model-specific regular expression and restrict scheduling

**Only after completing the verification above**, set an expression on the administration machine that retains the disk model prefix while allowing the serial number to vary. Review existing annotations/labels before updating them with `--overwrite`:

```bash
GPU_NODE=YOUR_VERIFIED_GPU_NODE
kubectl get node "$GPU_NODE" -o yaml
kubectl annotate node "$GPU_NODE" \
  'racer.unbounded-cloud.io/block-devices=^nvme-Microsoft_NVMe_Direct_Disk_[0-9a-fA-F]+$' \
  --overwrite
kubectl label node "$GPU_NODE" kaito.sh/racer-nvme=true --overwrite
```

The regular expression matches basenames under `/host/dev/disk/by-id`, without the path. `[0-9a-fA-F]+` matches hexadecimal serial numbers so that a replacement node is not tied to an old disk ID; it does not match duplicate `_1` aliases, `-part1` partitions, or other disk models. **This selects all matching NVMe disks, not necessarily just one**. If only some disks are approved for use, keep using a verified allowlist of exact IDs instead of this broader expression. Do not change it to `nvme-.*`.

After a node is deleted and recreated, repeat the disk review and annotation/label configuration; the regular expression does not automatically add this metadata to new nodes. For a first installation, complete this before creating the cache. **v0.27.0 reads device selection only at dataplane startup**: an existing Racer Pod does not immediately switch disks when its annotation changes. After disk use has been approved, the original node configuration has been backed up, and an acceptable cache-service interruption has been scheduled, recreate the Racer Pod on the target node and validate it using section 2.7. Do not force a switch by deleting slabs, checkpoints, or identity data, or by formatting disks.

When diagnosing `block device discovery failed; using slab files: InvalidConfiguration`, compare the node annotation, `racer.block_device_selector` and `racer.claimed_disks` from Racer's `/debug/hardware`, and the actual by-id names individually. An old serial number that does not match a new disk causes block-device selection to fail; the mere presence of local CSI does not prove a disk conflict. If the annotation has been updated but the runtime still shows the old selector, the change has not taken effect in that process. Ready status or a successful configuration write cannot replace validation of disk claims and object reads.

**Keep the scheduling restrictions**: the disk regular expression does not restrict Pod scheduling, and other nodes without matching devices may fall back to file caching. After installation, use the slab metrics described below to confirm that NVMe is actually being used.

Restrict scheduling through operator-supported overrides rather than editing its DaemonSet directly. First inspect the actual taints on the target node:

```bash
kubectl get node "$GPU_NODE" -o jsonpath='{.spec.taints}{"\n"}'
```

The configuration below allows only opt-in nodes and tolerates `nvidia.com/gpu:NoSchedule` and the `sku=gpu:NoSchedule` taint used by this PoC's A100 node. These are different keys and do not match each other. If `sku=gpu` is omitted, the DaemonSet may show `DESIRED=0` instead of creating a Pending Pod. Adjust the configuration to the actual taints; do not broaden it to tolerate all taints:

```bash
cat > /tmp/racer-placement.yaml <<'EOF'
apiVersion: overrides.unbounded-cloud.io/v1alpha1
overrides:
  - component: racer
    kind: DaemonSet
    patch:
      spec:
        template:
          spec:
            nodeSelector:
              kaito.sh/racer-nvme: "true"
            tolerations:
              - key: nvidia.com/gpu
                operator: Exists
                effect: NoSchedule
              - key: sku
                operator: Equal
                value: gpu
                effect: NoSchedule
EOF
kubectl unbounded overrides validate -f /tmp/racer-placement.yaml
kubectl -n unbounded-system get configmap unbounded-component-overrides \
  --ignore-not-found -o yaml
```

If the ConfigMap already exists, **review all data keys first**. Stop without overwriting it if it contains a Racer override or `kaito-racer.yaml`; continue only if it contains configuration for other components. The commands below create it only after an explicit NotFound result. For an existing ConfigMap, they merge the new key while preserving other component configuration. Stop on any query, create, or patch failure:

```bash
OVERRIDES_CM=$(kubectl -n unbounded-system get configmap unbounded-component-overrides \
  --ignore-not-found -o name)
if [ -z "$OVERRIDES_CM" ]; then
  kubectl -n unbounded-system create configmap unbounded-component-overrides \
    --from-file=kaito-racer.yaml=/tmp/racer-placement.yaml
else
  python3 - <<'PY' > /tmp/racer-placement-patch.json
import json
print(json.dumps({'data': {'kaito-racer.yaml': open('/tmp/racer-placement.yaml').read()}}))
PY
  kubectl -n unbounded-system patch configmap unbounded-component-overrides \
    --type=merge --patch-file=/tmp/racer-placement-patch.json
fi
```

### 2.5 Administration machine: Reuse the Model Streaming identity and add a binding for the Azure origin

This PoC can reuse the kubelet user-assigned managed identity from the [official KAITO Model Streaming guide](https://kaito-project.github.io/kaito/docs/model-mirror-streaming/), along with the same `KUBELET_*` and `OIDC_ISSUER` variables, without creating a separate origin identity.

**Reusing an identity does not mean reusing a ServiceAccount/FIC.** Preserve the original FIC for the streaming ServiceAccount from step 1. On the same identity, **add another FIC** for Racer's `system:serviceaccount:unbounded-system:racer`; do not replace the original binding. The example in step 5 explicitly uses `default/model-reader` for application metadata/config/listing, so you must also check or add a separate FIC for it as described in section 5.1. Even if `system:serviceaccount:default:kaito-model-streamer` already exists from step 1, it cannot be used by `default/model-reader`; both the namespace and ServiceAccount name must match exactly.

If you are still in the shell used for the official guide, you can reuse its identity variables. To support running this in a newly opened shell, the following commands restore the same variable names as the official guide from the AKS parameters in section 2.1. You must use the same cluster as Model Streaming in step 1:

```bash
: "${AKS_SUBSCRIPTION_ID:?}" "${AKS_RESOURCE_GROUP:?}" "${AKS_NAME:?}"
SUBSCRIPTION="$AKS_SUBSCRIPTION_ID"
RESOURCE_GROUP="$AKS_RESOURCE_GROUP"
CLUSTER_NAME="$AKS_NAME"

KUBELET_RESOURCE_ID=$(az aks show --subscription "$SUBSCRIPTION" \
  --resource-group "$RESOURCE_GROUP" --name "$CLUSTER_NAME" \
  --query identityProfile.kubeletidentity.resourceId -o tsv)
KUBELET_CLIENT_ID=$(az aks show --subscription "$SUBSCRIPTION" \
  --resource-group "$RESOURCE_GROUP" --name "$CLUSTER_NAME" \
  --query identityProfile.kubeletidentity.clientId -o tsv)
KUBELET_OBJECT_ID=$(az aks show --subscription "$SUBSCRIPTION" \
  --resource-group "$RESOURCE_GROUP" --name "$CLUSTER_NAME" \
  --query identityProfile.kubeletidentity.objectId -o tsv)
: "${KUBELET_RESOURCE_ID:?}" "${KUBELET_CLIENT_ID:?}" "${KUBELET_OBJECT_ID:?}"
KUBELET_IDENTITY_NAME=$(basename "$KUBELET_RESOURCE_ID")
KUBELET_IDENTITY_RG=$(echo "$KUBELET_RESOURCE_ID" | cut -d/ -f5)
OIDC_ISSUER=$(az aks show --subscription "$SUBSCRIPTION" \
  --resource-group "$RESOURCE_GROUP" --name "$CLUSTER_NAME" \
  --query oidcIssuerProfile.issuerUrl -o tsv)
: "${KUBELET_IDENTITY_NAME:?}" "${KUBELET_IDENTITY_RG:?}" "${OIDC_ISSUER:?}"

# Get the actual subscription from the identity resource ID; do not assume it is in the AKS subscription.
# Use a different name from the original streaming FIC; if a FIC with this name exists, verify its contents first.
az identity federated-credential create \
  --subscription "$(echo "$KUBELET_RESOURCE_ID" | cut -d/ -f3)" \
  --resource-group "$KUBELET_IDENTITY_RG" \
  --identity-name "$KUBELET_IDENTITY_NAME" \
  --name "racer-wi-${CLUSTER_NAME}" \
  --issuer "$OIDC_ISSUER" \
  --subject "system:serviceaccount:unbounded-system:racer" \
  --audiences "api://AzureADTokenExchange"
```

**Check whether existing Blob permissions cover the actual origin.** The official guide grants `Storage Blob Data Reader` at the AKS `MC_` resource-group scope. If the storage account used in step 1 is in that resource group, it can inherit the existing permissions without a duplicate grant. If the storage account is in another resource group/subscription, do not assume it is covered.

First fill in the actual subscription/resource group of the **existing storage account from step 1** and check permissions; do not create a new empty container:

```bash
export STORAGE_SUBSCRIPTION_ID=YOUR_EXISTING_STORAGE_SUBSCRIPTION_ID
export STORAGE_RESOURCE_GROUP=YOUR_EXISTING_STORAGE_RESOURCE_GROUP
STORAGE_ACCOUNT_RESOURCE_ID=$(az storage account show --subscription "$STORAGE_SUBSCRIPTION_ID" \
  -g "$STORAGE_RESOURCE_GROUP" -n "$ACCOUNT" --query id -o tsv)
: "${STORAGE_ACCOUNT_RESOURCE_ID:?}" "${CONTAINER:?}"
STORAGE_CONTAINER_RESOURCE_ID="$STORAGE_ACCOUNT_RESOURCE_ID/blobServices/default/containers/$CONTAINER"
printf 'Origin role scope: %s\n' "$STORAGE_CONTAINER_RESOURCE_ID"
az role assignment list \
  --subscription "$STORAGE_SUBSCRIPTION_ID" \
  --assignee-object-id "$KUBELET_OBJECT_ID" \
  --scope "$STORAGE_CONTAINER_RESOURCE_ID" \
  --include-inherited \
  --fill-principal-name false \
  --query '[].{Role:roleDefinitionName,Scope:scope,PrincipalId:principalId}' \
  -o table
```

Only after confirming that no Blob read permission covers the target container should an administrator with role-assignment permissions add it:

```bash
az role assignment create --subscription "$STORAGE_SUBSCRIPTION_ID" \
  --assignee-object-id "$KUBELET_OBJECT_ID" --assignee-principal-type ServicePrincipal \
  --role 'Storage Blob Data Reader' --scope "$STORAGE_CONTAINER_RESOURCE_ID"
```

The Entra tenants of the identity and AKS OIDC must match this environment; do not assume that an identity from another tenant will work. The origin uses the token projected by the operator for the `unbounded-system/racer` ServiceAccount. Do not place Azure tokens in the provider/sidecar; this path does not support SAS/shared keys. FIC/RBAC propagation takes time, and actual origin reads must ultimately be validated. The presence of a role assignment does not guarantee network reachability.

> **Permission boundary:** A FIC determines only which ServiceAccount can use an identity; it does not isolate that identity's existing Azure permissions. Reusing the kubelet identity allows Racer to use the other permissions already granted to it; adding a container-scoped Reader role does not narrow those permissions. Reuse is acceptable for a controlled PoC. For production environments requiring least privilege and independent auditing, a dedicated identity with read access only to the target container is still recommended.

### 2.6 Administration machine: Create the ClusterCache last

After confirming that the nodes, disks, placement, and identity are ready, create (do not overwrite) the cache for the model container from step 1:

```bash
kubectl create -f - <<EOF
apiVersion: racer.unbounded-cloud.io/v1alpha1
kind: ClusterCache
metadata:
  name: ${CACHE_NAME}
spec:
  origin:
    azure:
      containerURL: https://${ACCOUNT}.blob.core.windows.net/${CONTAINER}
      credential:
        workloadIdentity:
          clientID: ${KUBELET_CLIENT_ID}
EOF
kubectl -n unbounded-system get daemonset racer
```

ClusterCache is cluster-scoped and does not need a workload namespace. Only now does the operator deploy `daemonset/racer`, whose `dataplane` container includes the Azure origin and elected control seats. If the last command returns NotFound, wait briefly and query again. Investigate other errors immediately, and proceed to the checks in the next section only after the DaemonSet appears. The container URL cannot be changed; create a new cache to change the origin. Do not add a `rawNVMe` field, which does not exist in v0.27.0.

### 2.7 Administration machine: Confirm that every target node actually uses NVMe

```bash
kubectl -n unbounded-system rollout status daemonset/racer --timeout=5m
kubectl unbounded overrides status
kubectl get nodes -l kaito.sh/racer-nvme=true
kubectl -n unbounded-system get daemonset racer -o yaml
kubectl -n unbounded-system get pods -o wide
kubectl -n unbounded-system get leases -l racer.unbounded-cloud.io/control=true
# For each target GPU node, enter its actual Racer Pod name and check it individually:
RACER_POD=YOUR_RACER_POD_ON_THIS_GPU_NODE
kubectl -n unbounded-system logs "$RACER_POD" -c dataplane
```

Proceed with deploying the KAITO Racer Workspace only after the first two checks below pass. Validate actual reads after completing steps 3 through 5:

- Overrides have no errors, and the actual DaemonSet selector/taint tolerations match the plan. **Each opt-in GPU node has exactly one Ready Racer Pod**, and non-target nodes have no Racer Pods. Do not rely solely on the DaemonSet's aggregate Ready count.
- Each Pod's startup logs confirm selection of the expected devices on its node. Investigate rejected devices, insufficient capacity, and fallback to file slabs. Fallback occurs when no device matches or a device is unavailable; **Ready does not mean NVMe validation succeeded**. Stop if there is no evidence of device use; do not present file-cache testing as NVMe testing. `/var/lib/racer/slabs` still stores checkpoints, so the directory's presence does not indicate fallback. Preserve the identity/checkpoint directories.
- Logs show no origin authentication/authorization errors, but this alone does not validate read permissions. After completing steps 3 through 5, perform actual cold/warm reads using the existing model from step 1 and verify successful origin reads and cache hits. Diagnose 403/503 responses during FIC/RBAC propagation; do not hide failures with transparent Azure fallback. All inference ranks must run on target nodes that actually have a Racer socket.

The above is the first-install procedure. The Racer DaemonSet/Pod has been observed as Ready once in a test cluster; this does not mean NVMe, model-read, or performance acceptance testing is complete. Step 5 is still required.

## Step 3: Build and push the KAITO controller and runtime

**A new dedicated base image is not required.** Reuse an existing, pullable, compatible KAITO vLLM runtime that preserves the Ray/vLLM environment and includes `runai-model-streamer` and `runai-model-streamer-azure`, **both at 0.16.0**. The example below uses `0.7.1`, already published in MCR, matching the default base image in the Racer Dockerfile. It builds only the controller and a derived runtime containing the provider; it does not change the base-image configuration of other presets in this branch. The Dockerfile runs runtime/ABI checks. After a successful build, you must still validate the health-check scripts in the image and complete inference in the cluster.

```bash
set -e # Stop on build/check failure; do not push an unchecked image.
git clone --branch poc/racer-model-streaming https://github.com/andyzhangx/kaito.git
cd kaito
export REGISTRY=YOUR_REGISTRY
export OUTPUT_TYPE=type=docker ARCH=amd64 PLATFORMS=linux/amd64
export VERSION=0.13.0-racer
export EXISTING_RUNTIME_BASE=mcr.microsoft.com/aks/kaito/kaito-base:0.7.1
# Use a new runtime tag for each rebuild; do not overwrite a deployed tag.
export RACER_STREAMING_IMAGE="$REGISTRY/kaito-vllm-racer:0.13.0-racer2"
make docker-build-workspace ARCH=amd64
docker buildx build --platform linux/amd64 --load \
  --build-arg KAITO_BASE_IMAGE="$EXISTING_RUNTIME_BASE" \
  -f docker/racer-streaming/Dockerfile -t "$RACER_STREAMING_IMAGE" .

# Check provider compatibility and scripts used by the controller's probes.
docker run --rm --entrypoint python3 "$RACER_STREAMING_IMAGE" \
  /opt/kaito/racer/check_runtime.py
docker run --rm --entrypoint python3 "$RACER_STREAMING_IMAGE" -c \
  'from pathlib import Path; paths = [Path("/workspace/vllm/inference_api.py"), Path("/workspace/vllm/benchmark_entrypoint.py"), Path("/workspace/vllm/lmcache_server.py")]; missing = [str(p) for p in paths if not p.is_file()]; assert not missing, f"Missing runtime/probe scripts: {missing}"; print("Runtime/probe scripts: OK")'

docker push "$REGISTRY/workspace:$VERSION"
docker push "$RACER_STREAMING_IMAGE"
```

`type=docker` / `--load` loads images locally only; it does not push them. An isolated builder must be able to pull the existing runtime from the registry. `KAITO_BASE_IMAGE` is the build argument actually used by this Dockerfile, not a requirement to build another image. These KAITO build commands do not produce Racer's own images.

Alternatively, use the following make command instead of `docker buildx build` above. The base-image registry and output image can be specified separately:

```bash
make docker-build-racer-streaming \
  ARCH=amd64 PLATFORMS=linux/amd64 \
  REGISTRY=mcr.microsoft.com/aks/kaito \
  KAITO_BASE_IMG_NAME=kaito-base KAITO_BASE_IMG_TAG=0.7.1 \
  RACER_STREAMING_IMAGE="$RACER_STREAMING_IMAGE" \
  OUTPUT_TYPE=type=docker
```

After building with make, run the same runtime/script checks above before pushing the image. File existence is only a basic check; it does not mean `--health-check` succeeds in the actual Pod environment. You must ultimately validate the probes and continued operation. A script in the `lmcache-mp-server` sidecar does not substitute for the same script in the inference container, because an exec probe runs inside its own container.

**Do not put `ARG KAITO_BASE_IMAGE=...` on the make command line.** `ARG` is a Dockerfile instruction; on a make command line it is treated as an additional build target. The make target generates `--build-arg` from `REGISTRY/KAITO_BASE_IMG_NAME:KAITO_BASE_IMG_TAG`. The Dockerfile provides a valid default for `KAITO_BASE_IMAGE` to eliminate the `InvalidDefaultArgInFrom` check warning; a build argument supplied on the command line still overrides that default. The default does not fix an explicitly supplied image that does not exist. Use a new tag or digest when updating a deployment to prevent nodes from reusing an old cached image.

## Step 4: Configure the existing KAITO controller

This PoC uses `kubectl edit deployment` to modify the image and startup arguments of the **existing** workspace controller directly. It does not require a Helm values file or install a second controller. The prerequisite is that the CRDs, RBAC, StorageClass, and Workload Identity required for ordinary ModelMirror/streaming have already been configured according to the streaming guide. Editing the Deployment does not create these dependencies, install Racer, or create a ClusterCache.

**First determine how the controller is managed.** A Helm-installed Deployment can be edited manually as a temporary measure, but a later Helm upgrade/rollback may overwrite the changes. If an AKS managed add-on, Operator, or GitOps system manages it, changes may also be reverted automatically. Update it through the supported management interface instead of repeatedly fighting the reconciler. The following procedure applies only to an existing Deployment that permits manual maintenance.

### 4.1 Locate and back up the existing Deployment

```bash
kubectl get deployment -A
export KAITO_CONTROLLER_NAMESPACE=YOUR_EXISTING_CONTROLLER_NAMESPACE
export KAITO_DEPLOYMENT=YOUR_EXISTING_WORKSPACE_CONTROLLER_DEPLOYMENT

# Inspect container names, images and all existing arguments before editing.
kubectl -n "$KAITO_CONTROLLER_NAMESPACE" get deployment "$KAITO_DEPLOYMENT" \
  -o jsonpath='{range .spec.template.spec.containers[*]}{"Container: "}{.name}{"\nImage: "}{.image}{"\nArgs:\n"}{range .args[*]}{.}{"\n"}{end}{"\n"}{end}'
export KAITO_CONTROLLER_CONTAINER=YOUR_EXISTING_CONTROLLER_CONTAINER_NAME

KAITO_DEPLOYMENT_BACKUP=$(mktemp /tmp/kaito-controller-before.XXXXXX.yaml)
kubectl -n "$KAITO_CONTROLLER_NAMESPACE" get deployment "$KAITO_DEPLOYMENT" -o yaml \
  > "$KAITO_DEPLOYMENT_BACKUP"
printf 'Deployment backup: %s\n' "$KAITO_DEPLOYMENT_BACKUP"

# Print actual image references from step 3; kubectl edit does not expand shell variables.
printf 'Controller image: %s\nRuntime image: %s\n' \
  "$REGISTRY/workspace:$VERSION" "$RACER_STREAMING_IMAGE"
kubectl -n "$KAITO_CONTROLLER_NAMESPACE" edit deployment "$KAITO_DEPLOYMENT"
```

Keep `KAITO_CONTROLLER_NAMESPACE` at its original installation value; this is not a request to move the controller. `KAITO_CONTROLLER_CONTAINER` must be the workspace controller container identified above, not another sidecar in the same Pod. For example, if the existing controller is `kaito-workspace/workspace`, its namespace remains `kaito-workspace` and the Deployment name remains `workspace`. Only the `namespace` used to match the model Workspace in the binding below is set to `default`.

### 4.2 Modify the controller container's image and args

In the editor, locate the **controller container** under `spec.template.spec.containers` and make the following three changes. These are examples of fields/list items, **not a complete Deployment. Do not apply them directly with `kubectl apply` or use them to replace the entire args array**.

1. **Change `image`**: enter the actual controller image printed in step 3, for example `YOUR_REGISTRY/workspace:0.13.0-racer`. The image must contain this branch's implementation; merely adding `--racer-cache-bindings` to an old controller may cause an unknown-flag error and prevent startup. Do not enter literal `$REGISTRY` or `$VERSION` values in the editor.
2. **Modify the existing `--feature-gates=...` argument**: preserve all other gate values and set `ModelMirror` and `ModelStreaming` to `true`. If absent, append them to the same argument; do not add a duplicate `--feature-gates` argument. For example, **only if the original argument contains exactly these three gates**:

   ```yaml
   # Before
   - --feature-gates=disableNodeAutoProvisioning=true,ModelMirror=false,ModelStreaming=false
   # After (replace the old item; do not keep both)
   - --feature-gates=disableNodeAutoProvisioning=true,ModelMirror=true,ModelStreaming=true
   ```

3. **Add or modify `--racer-cache-bindings`**: the entire single-quoted string below is **one item** in `args`. If the argument already exists, preserve the other bindings and merge this binding into the same JSON array; do not add a second argument with the same name.

   ```yaml
   - '--racer-cache-bindings=[{"namespace":"default","account":"YOUR_ACTUAL_STORAGE_ACCOUNT","container":"YOUR_ACTUAL_MIRROR_CONTAINER","cacheName":"kaito-model-cache","objectImage":"ghcr.io/azure/racer-object@sha256:5c43d6c4dd2a18998568be84252040f88f6be7b93ec2e55fdf0ddeb8a92663ba","runtimeImage":"YOUR_REGISTRY/kaito-vllm-racer:0.13.0-racer2","immutable":true}]'
   ```

   Replace all placeholders before saving:
   - `namespace` is the **model Workspace's namespace**, `default` in this example, not the controller or Racer namespace.
   - For `account` / `container`, use the actual storage location resolved from the Ready ModelMirror in step 1. For `cacheName`, use the ClusterCache name created in step 2. The controller matches the Workspace namespace and actual account/container; enabling Racer without a matching entry causes an error.
   - `objectImage` is the public Racer v0.27.0 sidecar image. Keep it at the same version as the Racer server; it is not the KAITO controller image.
   - For `runtimeImage`, enter the **actual value** of `$RACER_STREAMING_IMAGE` printed in step 3: the inference image containing the Racer provider. You can also use its immutable image digest. Do not use the controller image, an ordinary base image without the provider, or `latest`.
   - `immutable: true` is the administrator's commitment not to overwrite existing model blob keys; it does not automatically enable an Azure Blob immutability policy. This provider ABI does not carry an ETag. Use a new container or revision prefix when updating a model to avoid stale cache hits.

**When migrating a model Workspace from `kaito-workspace` to `default` in an existing installation**: if the controller image, feature gates, and other binding fields are already correct, change only `"namespace":"kaito-workspace"` to `"namespace":"default"` in the corresponding JSON object. Do not duplicate the argument or change the controller Deployment's `metadata.namespace`. First repeat step 1 to resolve the actual account/container of the Ready ModelMirror in `default`; keep the original values only after confirming that they still point to the same storage location. Leave bindings used by other Workspaces unchanged. Editing the example YAML does not automatically update the running controller's arguments.

**Preserve all other configuration**, especially the existing `--default-model-mirror-storage-class`, `--default-streaming-service-account`, other startup arguments, ServiceAccount, Workload Identity labels/environment variables, image-pull configuration, and scheduling constraints. Enabling the feature gates does not make all Workspaces use Racer automatically; each Workspace still needs the `kaito.sh/model-cache: racer` annotation from step 5.

### 4.3 Verify the controller update

After saving and exiting, changes to `image` / `args` in the Pod template automatically trigger a rolling update; an additional `rollout restart` is not needed.

```bash
kubectl -n "$KAITO_CONTROLLER_NAMESPACE" \
  rollout status deployment/"$KAITO_DEPLOYMENT" --timeout=5m
kubectl -n "$KAITO_CONTROLLER_NAMESPACE" get deployment "$KAITO_DEPLOYMENT" \
  -o jsonpath='{range .spec.template.spec.containers[*]}{"Container: "}{.name}{"\nImage: "}{.image}{"\nArgs:\n"}{range .args[*]}{.}{"\n"}{end}{"\n"}{end}'
kubectl -n "$KAITO_CONTROLLER_NAMESPACE" logs deployment/"$KAITO_DEPLOYMENT" \
  -c "$KAITO_CONTROLLER_CONTAINER" --tail=100
```

Confirm that the new image/arguments have taken effect and that there are no unknown-flag errors, binding validation failures, or image-pull failures. On failure, do not proceed to step 5. Inspect the new Pod's events/logs and review restoring the fields changed in this update from the backup. A successful controller rollout does not mean the model has loaded through Racer; the real inference and performance validation in step 5 is still required.

If an existing `default/racer-model` is stuck in Pending with `no administrator Racer binding for workspace namespace and resolved Azure account/container`, check whether **all three values match: Workspace namespace + actual Azure account + actual Azure container**. This is not the controller namespace. After updating the arguments and completing the rollout, the existing Workspace is reconciled again; there is no need to delete and recreate it to fix the binding:

```bash
kubectl -n default get workspace racer-model \
  -o jsonpath='{range .status.conditions[*]}{.type}{": "}{.status}{" - "}{.message}{"\n"}{end}'
kubectl -n default get pods -o wide
```

The disappearance of the binding error means only that this check has passed. If the new inference Pod is still Pending, continue inspecting Pod events and use step 2 to verify the target GPU node's NVMe preparation, `kaito.sh/racer-nvme=true` label, and Racer DaemonSet coverage. Automatically created or replacement GPU nodes may not inherit this preparation. Do not blindly add labels or format disks merely to clear Pending status. Identity federation still requires a separate check for `system:serviceaccount:default:model-reader` in step 5.

## Step 5: Validate inference and performance with a real model

**The acceptance goal is to load the model through Racer and complete real inference, not merely observe Workspace Ready or a single Range request.** This procedure uses `Qwen/Qwen3-Coder-30B-A3B-Instruct` throughout, reusing its Ready ModelMirror from step 1. All three comparison cases must use the same model, immutable weights, and inference configuration.

`A3B` means approximately 3B parameters are activated per token, not that only 3B weights need to be loaded. For roughly 30B unquantized parameters, BF16/FP16 weights alone require about 60 GB, plus KV cache and runtime workspace. The example retains `Standard_NC24ads_A100_v4` with a single A100 80 GB GPU. Before deployment, verify actual GPU memory, dtype, `max_model_len`, concurrency, and KV cache configuration; do not simply use the model's maximum context length and assume it will fit. Confirm that vLLM in the built runtime supports the model architecture, and keep versions and parameters identical across all three cases.

### 5.1 Prepare the model, identity, and an idle GPU

After completing steps 3 and 4, first edit the [Workspace example](../examples/racer-model-streaming-poc.yaml): enter the client ID for `model-reader` and verify the preset/GPU. This identity must have the FIC subject **`system:serviceaccount:default:model-reader`** and the Blob read permissions required in step 1. A FIC subject for the old namespace does not apply to `default`; separately verify and configure the correct federation. The `default` namespace already exists; do not recreate it or delete it during cleanup. Create the example ServiceAccount only during initial preparation, or update it after review; do not overwrite existing identity configuration in every test round.

#### 5.1.1 Check and configure the FIC for the actual inference ServiceAccount

This example explicitly selects `default/model-reader` with `kaito.sh/streaming-service-account: model-reader`; the controller's `--default-streaming-service-account=kaito-model-streamer` does not override this selection. **The same kubelet managed identity can have multiple FICs, but different ServiceAccounts cannot share the same subject:**

| ServiceAccount / FIC subject | Purpose |
| --- | --- |
| `system:serviceaccount:default:kaito-model-streamer` | Preserve its FIC if the existing Model Streaming setup uses this SA |
| `system:serviceaccount:default:model-reader` | Azure metadata/config/listing for this PoC's inference Pod; must match |
| `system:serviceaccount:unbounded-system:racer` | Racer Azure origin, configured in step 2; cannot replace the inference Pod's FIC |

The following example reuses the **kubelet user-assigned managed identity** from section 2.5. This is an Azure managed identity: manage its bindings with `az identity federated-credential`, not by modifying an Entra App Registration. Run these commands on an administration machine signed in to the correct tenant with FIC management permissions for this identity; kubeconfig alone is insufficient to modify Azure FICs. If you selected a dedicated inference identity, inspect and configure that identity instead; do not add the FIC to the wrong kubelet identity.

Reuse the variables from section 2.5. In a newly opened shell, first rerun its identity/OIDC queries, then inspect the existing FICs:

```bash
: "${KUBELET_RESOURCE_ID:?}" "${KUBELET_CLIENT_ID:?}" \
  "${KUBELET_IDENTITY_RG:?}" "${KUBELET_IDENTITY_NAME:?}" "${OIDC_ISSUER:?}"
KUBELET_IDENTITY_SUBSCRIPTION=$(echo "$KUBELET_RESOURCE_ID" | cut -d/ -f3)
: "${KUBELET_IDENTITY_SUBSCRIPTION:?}"
printf 'Expected model-reader client ID: %s\nExpected issuer: %s\n' \
  "$KUBELET_CLIENT_ID" "$OIDC_ISSUER"
az identity federated-credential list \
  --subscription "$KUBELET_IDENTITY_SUBSCRIPTION" \
  --resource-group "$KUBELET_IDENTITY_RG" \
  --identity-name "$KUBELET_IDENTITY_NAME" \
  --query '[].{name:name,subject:subject,issuer:issuer,audiences:audiences}' \
  -o json
```

**Inspect the output before deciding whether to create a FIC**. There must be an entry with subject `system:serviceaccount:default:model-reader`, an issuer exactly matching the current cluster's `$OIDC_ISSUER` (including the trailing `/`), and audience `api://AzureADTokenExchange`. If an exact match already exists, skip creation; it does not need to use the name below. Stop if the query fails. Run the following only after confirming that no matching entry exists and the name `kaito-default-model-reader` is unused:

```bash
az identity federated-credential create \
  --subscription "$KUBELET_IDENTITY_SUBSCRIPTION" \
  --resource-group "$KUBELET_IDENTITY_RG" \
  --identity-name "$KUBELET_IDENTITY_NAME" \
  --name kaito-default-model-reader \
  --issuer "$OIDC_ISSUER" \
  --subject system:serviceaccount:default:model-reader \
  --audiences api://AzureADTokenExchange
```

If an entry with the same name exists but its contents do not match, stop and review its purpose rather than overwriting it. Preserve the existing FICs for streaming, Racer, and other components. Set `model-reader`'s `azure.workload.identity/client-id` in the Workspace example to the actual `$KUBELET_CLIENT_ID`. Also verify any existing SA; do not create only the FIC while leaving another identity's client ID in place. The permission boundary for identity reuse remains as described in section 2.5. Adding a FIC does not narrow the kubelet identity's existing permissions, nor does it require granting the same Blob RBAC again.

**Troubleshooting `AADSTS700213` / CrashLoopBackOff:** If the main container logs show `No matching federated identity record found for presented assertion subject 'system:serviceaccount:default:model-reader'`, federation matching for that identity has failed. This is not the controller's Racer binding, nor is it proof of a Blob RBAC denial. Blob listing and configuration reads during vLLM startup still use the Azure SDK + Workload Identity. Even if ModelMirror, the Racer sidecar, and the DaemonSet are Ready, a missing FIC causes the inference process to exit with an authentication exception.

For an existing `default/racer-model-0`, fix the FIC, wait for propagation/automatic container retries, then check with the commands below. Skip them if this Pod does not yet exist during the first deployment. Fixing the FIC does not require deleting the Workspace or modifying the controller binding. First confirm that the authentication error is gone, then validate actual Blob reads, model loading, and inference readiness. Successful FIC creation is not equivalent to complete acceptance testing.

```bash
kubectl -n default get serviceaccount model-reader \
  -o jsonpath='{.metadata.annotations.azure\.workload\.identity/client-id}{"\n"}'
kubectl -n default get pod racer-model-0 \
  -o jsonpath='{.spec.serviceAccountName}{"\n"}'
kubectl -n default logs racer-model-0 -c racer-model --tail=100
kubectl -n default get pod racer-model-0
```

#### 5.1.2 Check for an idle GPU and prepare the test configuration

```bash
export NS=default
export GPU_NODE=YOUR_VERIFIED_IDLE_A100_NODE
export MODEL=Qwen/Qwen3-Coder-30B-A3B-Instruct
export BENCH_ID=$(date -u +%Y%m%d%H%M%S)
export RESULTS="$PWD/racer-results-$BENCH_ID"
mkdir -p "$RESULTS"
kubectl get workspace -A
kubectl get pods -A --field-selector "spec.nodeName=$GPU_NODE" -o wide
kubectl describe node "$GPU_NODE"
kubectl -n "$NS" get serviceaccount model-reader
kubectl get node "$GPU_NODE" --show-labels
```

Confirm that the target node has sufficient **unallocated** GPU/CPU/memory and that the NVMe approval, device verification, and Racer Ready checks in step 2 are complete. If the only GPU is occupied by an existing model, **stop and obtain permission for a service interruption**. First save the original Workspace/configuration and a recovery plan. Do not directly delete a serving Workspace, fight the controller by changing replica counts, or automatically add a billable GPU node for testing.

The following configuration pins the test Workspace to the verified node's hostname label rather than relying on a generic `apps` label. The node must also have `kaito.sh/racer-nvme=true`. Stop if it does not meet the resource requirements; do not assume that a node newly created by KAITO comes with reviewed disks and a prepared cache.

### 5.2 Run direct Azure, first Racer load, and warm Racer load sequentially

| CASE | `kaito.sh/model-cache` | Purpose |
| --- | --- | --- |
| `azure` | `disabled` | Keep ModelStreaming enabled and use direct Azure reads as the baseline |
| `racer-first` | `racer` | First load through Racer; metrics must establish whether the cache is truly cold |
| `racer-warm` | `racer` | After the previous case exits, load the same weights in a new Pod to verify cache reuse |

**Create only one case at a time**. Complete this section and sections 5.3–5.5 and save the results before releasing that test Workspace's GPU and proceeding to the next case. Do not switch paths by modifying the annotation of a running Workspace; the existing StatefulSet may not update all fields.

The following generation commands require Python 3 and PyYAML on the administration machine. Prepare the identity in the example first. These commands extract only the Workspace and do not reapply the Namespace/ServiceAccount:

```bash
export CASE=azure # For subsequent rounds, change to racer-first, then racer-warm
export WS="racer-bench-$BENCH_ID-$CASE"
export GPU_HOSTNAME=$(kubectl get node "$GPU_NODE" -o jsonpath='{.metadata.labels.kubernetes\.io/hostname}')
: "${GPU_HOSTNAME:?}"
python3 - <<'PY' > "$RESULTS/$CASE.workspace.json"
import json, os, yaml
with open('examples/racer-model-streaming-poc.yaml') as f:
    ws = next(d for d in yaml.safe_load_all(f) if d and d.get('kind') == 'Workspace')
case = os.environ['CASE']
assert case in ('azure', 'racer-first', 'racer-warm')
ws['metadata']['name'] = os.environ['WS']
ws['metadata']['namespace'] = os.environ['NS']
ws['metadata']['labels'] = {'racer-benchmark-id': os.environ['BENCH_ID']}
ws['metadata']['annotations']['kaito.sh/model-cache'] = 'disabled' if case == 'azure' else 'racer'
ws['resource']['labelSelector']['matchLabels'] = {
    'kubernetes.io/hostname': os.environ['GPU_HOSTNAME'], 'kaito.sh/racer-nvme': 'true'}
ws['inference']['preset']['name'] = os.environ['MODEL']
print(json.dumps(ws, indent=2))
PY
# Save a Racer/origin metrics snapshot before creation, especially for racer-first; see below.
date -u +%FT%TZ > "$RESULTS/$CASE.apply-start.txt"
kubectl create -f "$RESULTS/$CASE.workspace.json"
kubectl -n "$NS" get workspace "$WS" -w
```

Exit the watch when Ready appears, then continue with the checks below. Liveness probes start only after the startup probe succeeds, so initial readiness, model loading, or a successful benchmark does not prove that the probes are healthy. Observe subsequent restartCount values and events as well. If the state is Failed, scheduling fails, or readiness takes too long, inspect events and stop that round; do not label a load after retries as a "cold start." Record the initial model mirror/download time separately. Before comparing performance, confirm that the same ModelMirror is Ready and record object versions/ETags/sizes. Do not count download time into Blob as Racer loading performance.

```bash
kubectl -n "$NS" get pods -l "kaito.sh/workspace=$WS" -o wide
kubectl -n "$NS" get workspace "$WS" -o yaml > "$RESULTS/$CASE.workspace-state.yaml"
kubectl -n "$NS" get pods -l "kaito.sh/workspace=$WS" -o json > "$RESULTS/$CASE.pods.json"
kubectl -n "$NS" get events --sort-by=.lastTimestamp > "$RESULTS/$CASE.events.txt"
export POD=YOUR_INFERENCE_POD APP_CONTAINER=YOUR_INFERENCE_CONTAINER
kubectl -n "$NS" logs "$POD" -c "$APP_CONTAINER" --timestamps > "$RESULTS/$CASE.runtime.log"
kubectl -n "$NS" get pod "$POD" \
  -o jsonpath='{range .status.containerStatuses[*]}{.name}{" image="}{.image}{" imageID="}{.imageID}{" restarts="}{.restartCount}{"\n"}{end}'
```

**If the model loads but the container repeatedly restarts, check the probes first.** One confirmed failure was an inference-container liveness probe running `python3 /workspace/vllm/lmcache_server.py --health-check` while the custom inference image lacked that script. Events showed both `Liveness probe failed: ... No such file or directory` and `Container ... failed liveness probe, will be restarted`. This is an incompatibility between the image and the controller's probe. Do not diagnose OOM solely from exit code `137` or attribute it to the earlier Racer 502.

```bash
kubectl -n "$NS" get events \
  --field-selector "involvedObject.name=$POD" --sort-by=.lastTimestamp
kubectl -n "$NS" logs "$POD" -c "$APP_CONTAINER" --previous --timestamps
kubectl -n "$NS" get pod "$POD" \
  -o jsonpath='{range .status.containerStatuses[*]}{.name}{" lastState="}{.lastState}{"\n"}{end}'
```

Prefer rebuilding the runtime with the required scripts and dependencies so that it is compatible with the controller's probes. Update the corresponding binding with a new tag/digest, then verify the actual imageID of the generated workload. Do not merely restart the old image repeatedly or disable liveness to hide the issue. If switching to HTTP `/health`, do so through a supported configuration source and confirm that required LMCache health checks are not lost. Do not directly modify a Pod that the controller will overwrite.

Check **every rank** individually: the model, dtype/quantization, parallelism, vLLM arguments, and GPU model must be consistent. Build the Racer runtime from the same base **digest** as the Azure baseline, and record the actual `imageID` and vLLM/runai-model-streamer versions for each application image. Do not derive a cache speedup ratio by comparing an ordinary runtime and a Racer runtime built from different base versions (or the same tag with different digests). If they are not aligned, report only their respective functional validation results.

The controller now explicitly injects `KAITO_RACER_PAGE_CACHE_PAGES=256` into the main inference container: **256 × 16 MiB = 4 GiB** of nominal provider-local page-cache capacity, versus the previous unset value using the provider default of **64 pages / 1 GiB**. This per-process cache is separate from the Racer dataplane's NVMe cache and resets when the inference process restarts. Allow additional memory for model loading and in-flight buffers; this capacity is not a process RSS limit. The standalone provider fallback remains 64 pages. Deploy the rebuilt controller and verify the environment on a newly reconciled/rolled-out pod before testing; changing source alone does not update a running process. This change does not alter the branch's sidecar CPU limit (2) or provider concurrency (16), and does not establish a performance improvement.

Both Racer cases must have the correct provider environment variables and a `racer-object` native sidecar (`restartPolicy: Always`), mount `/run/racer/${CACHE_NAME}/client`, and run `sidecar --api=azure --cache=... --listen=127.0.0.1:18080`. The Azure case must read directly from Azure, not Racer or a complete local weight cache; do not disable ModelStreaming. Do not enable the Racer webhook labels that would cause duplicate injection.

**Record startup timing and cache evidence:**
- Extract `metadata.creationTimestamp` and the `lastTransitionTime` of the `PodScheduled`/`Ready` conditions from the saved Pod JSON. Pod creation → Ready is end-to-end time, not pure model-loading time.
- Calculate model-loading duration from the load-start/load-completion entries in timestamped runtime logs. Account separately for image pulling, scheduling, image preparation, CUDA/JIT, HTTP server startup, and other stages; do not attribute the entire startup-time difference to storage.
- Before and after each round, save actual Racer/origin monitoring snapshots and the corresponding node dataplane/sidecar logs. Use metric names actually provided by the deployed version to compare changes in origin bytes read, requests/errors, and cache hits. Counter resets after restarts or traffic from other clients can contaminate the deltas.
- Count `racer-first` as a cold-cache run only if the weights have not been prefetched, there are cache misses, and there is evidence of origin reads. If this cannot be established, label it `cache-state=unknown`. Perform Range pre-reads after measuring model loading. **Do not clear/format shared NVMe or delete a shared cache, ModelMirror, or identity to manufacture a cold cache.**
- For `racer-warm`, retain the same node/cache/immutable objects, but recreate the inference Pod. Do not claim a warm-cache speedup if cache-hit evidence is insufficient or insufficient capacity causes eviction.

### 5.3 Send a real inference request

Run this in a separate terminal, binding only to localhost. Stop it with Ctrl-C when exiting or switching CASE:

```bash
kubectl -n "$NS" port-forward --address 127.0.0.1 "pod/$POD" 18000:5000
```

In the original terminal, query the model ID and request inference (5000 is the default KAITO runtime HTTP port; verify the actual Pod first):

```bash
export API=http://127.0.0.1:18000
curl --fail --silent --show-error "$API/v1/models" > "$RESULTS/$CASE.models.json"
export SERVED_MODEL=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["data"][0]["id"])' "$RESULTS/$CASE.models.json")
python3 - <<'PY' > "$RESULTS/$CASE.request.json"
import json, os
print(json.dumps({'model': os.environ['SERVED_MODEL'], 'messages': [
    {'role': 'user', 'content': 'What is 17 + 25? Answer the number, then explain briefly.'}],
    'temperature': 0, 'max_tokens': 128}))
PY
curl --fail --silent --show-error --max-time 120 \
  -H 'Content-Type: application/json' \
  --data-binary "@$RESULTS/$CASE.request.json" "$API/v1/chat/completions" \
  > "$RESULTS/$CASE.response.json"
python3 - <<'PY'
import json, os
with open(os.path.join(os.environ['RESULTS'], os.environ['CASE'] + '.response.json')) as f:
    r = json.load(f)
text = r['choices'][0]['message']['content']
assert text and '42' in text, r
assert r['usage']['completion_tokens'] > 0, r
print(text)
print(r['usage'])
PY
```

This is a basic correctness check, not a model-quality evaluation; do not require byte-for-byte identical output across the three cases. Diagnose errors, empty output, or unreasonable answers before proceeding. HTTP 200 alone is not sufficient for acceptance.

### 5.4 Measure first-response latency and generation throughput

The following small-scale streaming test uses only the Python standard library. It runs one warm-up request, then sends 20 requests at each concurrency level of 1/4, generating at most 128 tokens per request. It measures serving performance **after the model is Ready**, excluding weight loading. For formal load testing, increase the sample size during an approved window. P95 from 20 requests is only a smoke benchmark, not a production SLA.

```bash
cat > "$RESULTS/bench.py" <<'PY'
import concurrent.futures, json, math, os, time, urllib.request

api, model = os.environ['API'], os.environ['SERVED_MODEL']
def request(i):
    payload = {'model': model, 'messages': [{'role': 'user', 'content':
        f'Request {i}: Explain how a hash table handles collisions and give an example.'}],
        'temperature': 0, 'max_tokens': 128, 'stream': True,
        'stream_options': {'include_usage': True}}
    req = urllib.request.Request(api + '/v1/chat/completions',
        data=json.dumps(payload).encode(), headers={'Content-Type': 'application/json'})
    start = time.perf_counter()
    first = None
    usage = None
    done = False
    text = ''
    with urllib.request.urlopen(req, timeout=120) as response:
        for raw in response:
            if not raw.startswith(b'data:'):
                continue
            data = raw[5:].strip()
            if data == b'[DONE]':
                done = True
                break
            chunk = json.loads(data)
            if chunk.get('error'):
                raise RuntimeError(chunk['error'])
            usage = chunk.get('usage') or usage
            for choice in chunk.get('choices', []):
                content = choice.get('delta', {}).get('content') or ''
                if content:
                    if first is None:
                        first = time.perf_counter()
                    text += content
    end = time.perf_counter()
    assert done and first is not None and text and usage, 'incomplete SSE or missing usage'
    tokens = usage['completion_tokens']
    assert tokens > 0
    return {'request': i, 'ttft_s': first-start, 'latency_s': end-start,
            'completion_tokens': tokens, 'output_tokens_per_s': tokens/(end-start)}

def percentile(rows, key, p):
    values = sorted(r[key] for r in rows)
    return values[max(0, math.ceil(p*len(values))-1)]

request(-1)  # Warm-up, excluded from results; use the same request set in every round.
concurrency = int(os.environ.get('CONCURRENCY', '1'))
start = time.perf_counter()
with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
    rows = list(pool.map(request, range(20)))
wall = time.perf_counter() - start
print(json.dumps({'case': os.environ['CASE'], 'concurrency': concurrency,
    'requests': len(rows), 'wall_s': wall,
    'ttft_p50_s': percentile(rows, 'ttft_s', .5),
    'ttft_p95_s': percentile(rows, 'ttft_s', .95),
    'latency_p95_s': percentile(rows, 'latency_s', .95),
    'aggregate_output_tokens_per_s': sum(r['completion_tokens'] for r in rows)/wall,
    'samples': rows}, indent=2))
PY
CONCURRENCY=1 python3 "$RESULTS/bench.py" > "$RESULTS/$CASE.c1.json"
CONCURRENCY=4 python3 "$RESULTS/bench.py" > "$RESULTS/$CASE.c4.json"
```

Here, `ttft_s` is the client-observed latency to the first **nonempty content chunk**. `output_tokens_per_s` is the request's end-to-end output rate, including prefill/queueing, not pure decode tokens/s. Use aggregate throughput for concurrent requests rather than simply adding per-request rates. If the service does not support SSE usage, stop and adapt the test to its actual API; do not substitute character counts for token counts.

Use the same client, request set, order, and prefix/KV/LMCache configuration for all three cases, and record actual token counts. Port-forwarding adds latency, so the procedure above is for smoke comparisons under identical conditions. High-load conclusions should use an in-cluster client with the same node placement. Racer optimizes weight reads/cold starts; **steady-state tokens/s is not necessarily expected to improve once the model resides on the GPU**.

### 5.5 Perform supplementary read validation, release test resources, and summarize

After measuring loading in each Racer case, perform a real Range read inside every rank's application container to validate the sidecar path and response contract (the HTTP path is `/<container>/<blob-key>`):

```bash
export BLOB_KEY=YOUR_ACTUAL_SAFETENSORS_BLOB_KEY
kubectl -n "$NS" exec -i "$POD" -c "$APP_CONTAINER" -- \
  python3 - "$CONTAINER" "$BLOB_KEY" <<'PY'
import sys, urllib.parse, urllib.request
path = '/' + urllib.parse.quote(sys.argv[1], safe='') + '/' + urllib.parse.quote(sys.argv[2], safe='/')
r = urllib.request.urlopen(urllib.request.Request('http://127.0.0.1:18080' + path,
    headers={'Range': 'bytes=0-15'}), timeout=30)
body = r.read()
assert r.status == 206 and len(body) == 16
assert r.headers['Content-Range'].startswith('bytes 0-15/')
print(r.status, r.headers['Content-Range'], body.hex())
PY
```

For 403 responses, check account/container and origin FIC/RBAC. For 503 responses or hostPath failures, check the target node's dataplane/socket. Verify that the reviewed NVMe devices are actually used, with no fallback to file slabs. Ready status or a single successful Range request cannot replace evidence of reading the complete model.

After saving the round's logs/metrics/inference results, stop port-forwarding. Release the test Workspace **only if both its name and label below belong to this test and deletion is permitted**. Do not delete the Namespace, ServiceAccount, ModelMirror, cache, or any existing serving Workspace:

```bash
case "$WS" in
  "racer-bench-$BENCH_ID-azure"|"racer-bench-$BENCH_ID-racer-first"|"racer-bench-$BENCH_ID-racer-warm") ;;
  *) echo 'Refusing to delete a non-benchmark Workspace' >&2; exit 1 ;;
esac
ACTUAL_ID=$(kubectl -n "$NS" get workspace "$WS" -o jsonpath='{.metadata.labels.racer-benchmark-id}')
if [ "$ACTUAL_ID" != "$BENCH_ID" ]; then
  echo 'Benchmark label mismatch; stop' >&2; exit 1
fi
kubectl -n "$NS" delete workspace "$WS" --wait=true --timeout=5m
kubectl -n "$NS" get pods -l "kaito.sh/workspace=$WS" -o wide
```

Confirm that the associated inference Pods have exited and the GPU has been released before returning to section 5.2 to select the next CASE. Do not delete shared model resources. If an existing service was paused with approval, restore it using the previously saved recovery plan after all three cases finish, and revalidate the service.

Finally, summarize all three cases: model/object versions, image and library versions, GPU, cache-state evidence, mirror/image-pull time, Pod → Ready time, model-loading duration, TTFT P50/P95, end-to-end latency P95, aggregate tokens/s, actual output token counts, errors, and origin-byte deltas. Calculate loading speedup ratios only when configurations match and cold/warm states are supported by evidence. Mark unmeasured fields as "not measured"; do not fill in estimated gains.

## Validation boundaries

Earlier PoC records include Go controller/provider unit tests, provider race tests, 9 real `.so` ABI tests, controller compilation, and Helm rendering; this does not mean these checks were rerun for every documentation update. The v0.27.0 upgrade checked the tagged source, release-package checksums, CLI help, offline override validation, and release BOM/public image manifests. The sidecar flags, `/run/racer/<cache>/client`, `/<container>/<blob>`, and single-Range/206/Content-Range contract in the source remain consistent with the provider, so no KAITO provider ABI change is required. This is not an integration test running the real v0.27.0 dataplane. An earlier update reran the controller/provider ordinary unit tests, Helm lint/render, 10 storage-resolution mock scenarios, and Bash syntax checks successfully. That validation environment lacked GNU Make and a C compiler, so the full Make checks, race tests, and `.so` ABI tests could not be rerun. Subsequent cluster checks confirmed that the custom controller image was running and the Racer DaemonSet reached `DESIRED=CURRENT=READY=1` after the `sku=gpu:NoSchedule` toleration was added. These observations do not establish acceptance of image-build reproducibility, NVMe use, or Azure origin reads. **The three-case real-model/performance procedure added to this document has not been executed, and no performance results are available.** Local syntax/mock checks cannot replace the deployment acceptance testing above.

For this English-only revision, validation covered the absence of Chinese characters, Bash syntax, embedded Python syntax, relative links, pinned hashes, and preservation of command logic. Application tests were not completed: GNU Make and a C compiler were unavailable, and the local Go installation lacked its standard-library sources. The URL-escaping test fixture now uses an equivalent Unicode escape without changing its runtime string value. No deployment, cluster test, or performance measurement was performed for this revision.

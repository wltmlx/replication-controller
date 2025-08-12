# 🚀 Kubernetes → Rundeck Image Mirror Controller

## Overview

This project provides a **Kubernetes-native image pre-flight controller** that:
- Ensures every image used in the cluster exists in **internal Artifactory** before Pods start.
- If a requested image is missing, **triggers a Rundeck job** to mirror it from Docker Hub → Artifactory using [skopeo](https://github.com/containers/skopeo).
- Keeps the cluster fully **isolated from Docker Hub** (no egress required).
- Supports **multi-arch images**, digest pinning, and safe retries.

The mirroring is **executed off-cluster** by Rundeck runners with Internet access.

---

## Architecture

1. **Workloads reference only Artifactory images**  
   e.g. `artifactory.example.com/docker/library/nginx:1.27`

2. **Controller watches Pods** in all namespaces:
   - On create/update:  
     - For each image pointing to Artifactory, check if that tag/digest exists in Artifactory (via Registry v2 API).
     - If missing, derive the matching Docker Hub source path.
     - Call Rundeck’s `run-job` API with parameters.

3. **Rundeck job runs Python script**:
   - Uses `skopeo copy` to mirror `docker.io/...` → `artifactory.example.com/...`.
   - Multi-arch support with `--all`.
   - Registry authentication for source/destination pulls from secure Rundeck environment variables.

4. **Controller polls Artifactory** until image appears (200 OK on manifest endpoint), emitting Kubernetes Events:
   - `"MirroringRequested"`
   - `"MirroringExecutionStarted"`
   - `"MirroringCompleted"` / `"MirroringTimeout"`

5. **Pods pull from Artifactory only**:
   - Either they retry automatically (`ImagePullBackOff` → retry) or an optional initContainer waits until available.

---

## Components

### In Kubernetes
- `image-mirror-controller` Namespace
- ConfigMap: Artifactory/Rundeck endpoints, job ID, concurrency, polling timings.
- Secret: Rundeck API token (no Docker Hub or Artifactory creds stored in cluster).
- RBAC: watch Pods, create Events.
- Deployment: the pre-flight controller binary.
- Optional initContainer snippet for workloads to wait for availability.

### In Rundeck
- Job with options:
  - `src_image` (docker.io/…)
  - `dest_image` (artifactory.example.com/…)
  - `all` (true/false)
- Python script step (provided) that uses skopeo to copy source → destination.

---

## Install & Deployment

### 1. Prepare Namespace
```
kubectl apply -f ns.yaml
```

### 2. Configure
Edit and apply:
```
kubectl apply -f configmap.yaml
kubectl apply -f secret-rundeck.yaml
```
> The Rundeck API token must be base64-encoded in `secret-rundeck.yaml`.

### 3. RBAC
```
kubectl apply -f rbac.yaml
```

### 4. Build & Push Controller
```
docker build -t ghcr.io/company/image-mirror-controller:1.0.0 .
docker push ghcr.io/company/image-mirror-controller:1.0.0
```
> Ensure the Deployment in `deployment.yaml` points to your built image.

### 5. Deploy Controller
```
kubectl apply -f deployment.yaml
```

---

## Rundeck Job Setup

### Requirements
- Runner node with:
  - Internet access to Docker Hub
  - Push access to Artifactory
  - Python 3.8+
  - `skopeo` installed
- Set secure environment variables in Rundeck:
  - `DOCKERHUB_USER` / `DOCKERHUB_PASS`
  - `ART_USER` / `ART_PASS`
  - (Optional) `SOURCE_TLS_VERIFY` / `DEST_TLS_VERIFY`

### Job Options
| Name       | Type    | Required | Example |
|------------|---------|----------|---------|
| src_image  | String  | Yes      | `docker.io/library/nginx:1.27` |
| dest_image | String  | Yes      | `artifactory.example.com/docker/library/nginx:1.27` |
| all        | Boolean | No       | `true` |

### Script Step
Choose **Script** → paste the provided [Python script](rundeck_mirror.py).  
Make sure it is executable and interpreter is `/usr/bin/env python3`.

### Execution
When triggered by the controller, the job will:
1. Log source digest (optional).
2. Run `skopeo copy` with `--all`/credentials/TLS flags.
3. Log the resulting destination digest.
4. Return JSON to stdout for traceability.


## How It Works in Action

1. Dev deploys:
   ```
   image: artifactory.example.com/docker/library/nginx:1.27
   ```
2. Controller sees Pod:
   - Checks Artifactory: **missing**
   - Maps to source: `docker.io/library/nginx:1.27`
   - Calls Rundeck: `src_image=docker.io/library/nginx:1.27`, `dest_image=...`, `all=true`
3. Rundeck executes skopeo copy
4. Controller polls: finds image in Artifactory
5. Pod’s initContainer passes → app starts

---

## Security Considerations
- The controller only stores Rundeck API token; all registry creds live in Rundeck.
- No Docker Hub egress allowed from cluster.
- Use `imagePullSecrets` for Artifactory in workloads or default namespace SA.
- Limit Rundeck job permissions to only what’s needed for mirroring.

---

## Troubleshooting

**Controller emits `ArtifactoryCheckError` events**  
→ Verify `ART_V2_BASE` and optional `ART_REGISTRY_AUTH_HEADER` in ConfigMap.

**Rundeck job fails**  
→ Check runner’s access to Docker Hub and Artifactory; ensure `skopeo` installed.

**Image never appears in Artifactory**  
→ Check Rundeck job logs for skopeo errors; possible tag or credential mismatch.

---

## References
- [Kubernetes client-go](https://github.com/kubernetes/client-go)
- [Rundeck Job API](https://docs.rundeck.com/docs/api/)
- [Skopeo documentation](https://github.com/containers/skopeo)
- [Docker Registry HTTP API V2](https://docs.docker.com/registry/spec/api/)

---

## License
Belongs to me
```
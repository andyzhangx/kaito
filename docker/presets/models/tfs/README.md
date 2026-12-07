# TFS Models Docker Preset

This directory contains the Dockerfile for building base images for TFS models.

It also contains the `build_oci_artifact.sh` script, which is used by GitHub Actions to package Hugging Face models as OCI artifacts using [AIKit](https://github.com/kaito-project/aikit).

## GPU base runtime

The Dockerfile is the maintained source for `make docker-build-kaito-base`; it
also builds and installs the opt-in native Racer cache provider. The build runs
`/opt/kaito/racer/check_runtime.py` against the installed RunAI core/Azure 0.17.1
wheel pair and provider ABI. No separate derived runtime image is needed.
Racer remains off unless configured by the controller and opted into by the
Workspace; its sidecar and DaemonSet are still separate requirements. See the
[Racer build instructions](../../../racer-streaming/README.md).
The CPU base Dockerfile is unchanged.

## build_oci_artifact.sh

This script automates the process of:
1. Parsing a Hugging Face model URL to extract the repository ID and revision.
2. Building an OCI artifact using `docker buildx build` with the `aikit` syntax.
3. Pushing the artifact to an Azure Container Registry (ACR) using `oras cp`.

### Usage

```bash
./build_oci_artifact.sh <model_version_url> <image_name> <registry> <image_tag> [hf_token]
```

### Arguments

- `model_version_url`: The full URL to the Hugging Face model (e.g., `https://huggingface.co/org/repo/tree/revision`).
- `image_name`: The name of the output image (e.g., `kaito-falcon-7b`).
- `registry`: The target registry (e.g., `myregistry.azurecr.io`).
- `image_tag`: The tag for the output image (e.g., `0.0.1`).
- `hf_token`: (Optional) Hugging Face token for accessing private models.

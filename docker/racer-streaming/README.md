# Racer streaming in the KAITO GPU base

See the [deployment and validation guide](../../docs/racer-model-streaming-poc.md).
The provider is now built directly into
[`kaito-base`](../presets/models/tfs/Dockerfile). The former derived-runtime
Dockerfile and `docker-build-racer-streaming` target are removed: build only the
GPU base, then use that image as the controller binding's `runtimeImage`.

```bash
make docker-build-kaito-base REGISTRY=andyzhangx \
  KAITO_BASE_IMG_NAME=kaito-base KAITO_BASE_IMG_TAG=0.7.1 \
  ARCH=amd64 OUTPUT_TYPE=type=docker

docker run --rm --entrypoint python3 andyzhangx/kaito-base:0.7.1 \
  /opt/kaito/racer/check_runtime.py
```

Use a new tag for deployment updates; the example tag does not make an older
published image compatible. `KAITO_BASE_IMG_TAG` is independent of `VERSION`.
With `OUTPUT_TYPE=type=docker`, the image is loaded locally, **not** pushed.
There is no intermediate KAITO image to publish before building the runtime.
`OUTPUT_TYPE=type=registry` explicitly exports to the registry instead.
A bare `ARG` is not valid make syntax; no `KAITO_BASE_IMAGE` argument is needed.

The GPU base compiles `tools/racer-cache-provider` in a separate Go stage and
installs only its native library and `check_runtime.py` under `/opt/kaito/racer`.
The existing core/Azure Model Streamer pins remain at 0.17.1. The build checks
both versions, the actual `owned` API needed by vLLM 0.34.0, native cache-loader
markers, and dlopens the provider to verify `cache_abi_version() == 1`,
`blob_read`, and `shutdown`. These checks do **not** establish end-to-end
GPU/cache correctness.

Use Linux amd64. The provider retains the Ubuntu 22.04 glibc 2.35 build baseline,
compatible with the Debian bookworm preset; the final-image dlopen check verifies
linkage. The Go toolchain does not enter the final image. The CPU base is unchanged.

Installing the provider does **not** activate Racer. The controller gates,
binding and Workspace opt-in are still required, as are the separate
`racer-object` sidecar and Racer DaemonSet. All environment configuration must be
injected before process startup (Go c-shared snapshots the process environment);
restart rather than changing it from Python after loading. Provider
account/container config is process-wide.

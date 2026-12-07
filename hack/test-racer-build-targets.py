# Copyright (c) KAITO authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Exercise real GNU Make with fake Docker/Go; never build or push images.

Run: MAKE=/path/to/make python3 hack/test-racer-build-targets.py
"""

import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
MAKE = os.environ.get("MAKE") or shutil.which("make")


class RacerBuildTargets(unittest.TestCase):
    def setUp(self):
        if not MAKE:
            self.fail("GNU Make is required; set MAKE to its executable path")
        self.tmp = tempfile.TemporaryDirectory(prefix="kaito-make-test-")
        self.addCleanup(self.tmp.cleanup)
        self.bin = Path(self.tmp.name)
        self.log = self.bin / "docker.jsonl"
        docker = self.bin / "docker"
        docker.write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, sys\n"
            "with open(os.environ['MOCK_DOCKER_LOG'], 'a') as f:\n"
            "    f.write(json.dumps(sys.argv[1:]) + '\\n')\n"
            "if sys.argv[1:] == ['buildx', 'ls']:\n"
            "    print('img-builder')\n"
            "elif sys.argv[1:3] not in (['buildx', 'use'], ['buildx', 'build']):\n"
            "    raise SystemExit('Unexpected Docker operation in mock')\n"
        )
        docker.chmod(0o755)
        go = self.bin / "go"
        go.write_text(
            '#!/bin/sh\nif [ "$2" = GOPATH ]; then echo /tmp/mock-gopath; fi\n'
        )
        go.chmod(0o755)
        self.env = dict(os.environ)
        for key in (
            "MAKEFLAGS",
            "MFLAGS",
            "GNUMAKEFLAGS",
            "MAKELEVEL",
            "MAKEFILES",
            "KAITO_BASE_IMG_NAME",
            "KAITO_BASE_IMG_TAG",
            "RACER_STREAMING_IMAGE",
            "IMG_TAG",
            "IMG_NAME",
            "BUILD_FLAGS",
        ):
            self.env.pop(key, None)
        self.env.update(
            PATH=str(self.bin) + os.pathsep + os.environ.get("PATH", ""),
            MOCK_DOCKER_LOG=str(self.log),
            REGISTRY="andyzhangx",
            OUTPUT_TYPE="type=docker",
            ARCH="amd64",
            PLATFORMS="linux/amd64",
            VERSION="0.13.0-racer",
            BUILDX_BUILDER_NAME="img-builder",
        )

    def run_make(self, target, *args, ok=True):
        result = subprocess.run(
            [MAKE, "--no-print-directory", target, *args],
            cwd=ROOT,
            env=self.env,
            capture_output=True,
            text=True,
            timeout=30,
        )
        if ok:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout)
        calls = (
            [json.loads(line) for line in self.log.read_text().splitlines()]
            if self.log.exists()
            else []
        )
        return result, calls

    def build_call(self, calls):
        builds = [c for c in calls if c[:2] == ["buildx", "build"]]
        self.assertEqual(len(builds), 1, calls)
        return builds[0]

    def test_base_default_image_and_preset(self):
        _, calls = self.run_make("docker-build-kaito-base", "ARCH=amd64")
        call = self.build_call(calls)
        self.assertIn("--platform=linux/amd64", call)
        self.assertIn("--output=type=docker", call)
        self.assertIn("./docker/presets/models/tfs/Dockerfile", call)
        self.assertIn("VERSION=v0.0.1", call)
        self.assertIn("MODEL_TYPE=text-generation", call)
        self.assertEqual(call[call.index("--tag") + 1], "andyzhangx/kaito-base:v0.0.1")

    def test_requested_base_only_command(self):
        _, calls = self.run_make(
            "docker-build-kaito-base",
            "REGISTRY=andyzhangx",
            "KAITO_BASE_IMG_NAME=kaito-base",
            "KAITO_BASE_IMG_TAG=0.7.1",
            "ARCH=amd64",
            "OUTPUT_TYPE=type=docker",
        )
        call = self.build_call(calls)
        self.assertIn("./docker/presets/models/tfs/Dockerfile", call)
        self.assertIn("VERSION=0.7.1", call)
        self.assertIn("--platform=linux/amd64", call)
        self.assertIn("--output=type=docker", call)
        self.assertEqual(call[call.index("--tag") + 1], "andyzhangx/kaito-base:0.7.1")
        self.assertFalse(any(arg.startswith("KAITO_BASE_IMAGE=") for arg in call))
        self.assertFalse(any(c[0] == "push" for c in calls))

    def test_overrides_and_registry_output(self):
        _, calls = self.run_make(
            "docker-build-kaito-base",
            "REGISTRY=registry.example",
            "KAITO_BASE_IMG_NAME=team/base",
            "KAITO_BASE_IMG_TAG=custom",
            "OUTPUT_TYPE=type=registry",
            "BUILD_FLAGS=--no-cache --progress=plain",
        )
        call = self.build_call(calls)
        self.assertIn("VERSION=custom", call)
        self.assertIn("--output=type=registry", call)
        self.assertIn("--no-cache", call)
        self.assertIn("--progress=plain", call)
        self.assertEqual(
            call[call.index("--tag") + 1], "registry.example/team/base:custom"
        )

    def test_cpu_uses_separate_dockerfile(self):
        _, calls = self.run_make("docker-build-kaito-base-cpu")
        call = self.build_call(calls)
        self.assertIn("./docker/presets/models/cpu/Dockerfile", call)
        self.assertEqual(
            call[call.index("--tag") + 1], "andyzhangx/kaito-base-cpu:0.0.2"
        )

    def test_existing_workspace_command_unchanged(self):
        _, calls = self.run_make("docker-build-workspace", "ARCH=amd64")
        call = self.build_call(calls)
        self.assertIn("./build/workspace/Dockerfile", call)
        self.assertIn("--platform=linux/amd64", call)
        self.assertIn("--output=type=docker", call)
        self.assertEqual(
            call[call.index("--tag") + 1], "andyzhangx/workspace:0.13.0-racer"
        )

    def test_derived_target_is_removed(self):
        _, calls = self.run_make("docker-build-racer-streaming", ok=False)
        self.assertEqual(calls, [])
        self.assertFalse((ROOT / "docker/racer-streaming/Dockerfile").exists())

    def test_dry_run_does_not_invoke_docker(self):
        result, calls = self.run_make("docker-build-kaito-base", "-n")
        self.assertEqual(calls, [])
        self.assertIn("docker buildx build", result.stdout)
        self.assertNotIn("KAITO_BASE_IMAGE=", result.stdout)


class RacerBaseDockerfile(unittest.TestCase):
    def test_provider_is_built_and_checked_in_gpu_base_only(self):
        dockerfile = (ROOT / "docker/presets/models/tfs/Dockerfile").read_text()
        self.assertIn("FROM golang:1.26.10-bookworm AS go-toolchain", dockerfile)
        self.assertIn("FROM ubuntu:22.04 AS provider-builder", dockerfile)
        builder, runtime = dockerfile.split("FROM dependencies AS base", 1)
        self.assertIn("COPY tools/racer-cache-provider/ ./", builder)
        self.assertIn("CGO_ENABLED=1 go test ./...", builder)
        self.assertIn("CGO_ENABLED=1 go build -trimpath -buildmode=c-shared", builder)
        self.assertIn(
            "COPY --from=provider-builder /out/libkaito_racer_cache.so "
            "/opt/kaito/racer/libkaito_racer_cache.so",
            runtime,
        )
        self.assertIn(
            "COPY tools/racer-cache-provider/check_runtime.py "
            "/opt/kaito/racer/check_runtime.py",
            runtime,
        )
        self.assertIn("RUN python3 /opt/kaito/racer/check_runtime.py", runtime)
        self.assertLess(
            runtime.index("pip3 check"),
            runtime.index("RUN python3 /opt/kaito/racer/check_runtime.py"),
        )
        self.assertNotIn("COPY --from=go-toolchain", runtime)
        for path in (
            "docker/presets/models/cpu/Dockerfile",
            "docker/presets/models/tfs-onnx/Dockerfile",
        ):
            self.assertNotIn("racer", (ROOT / path).read_text().lower())

    def test_provider_is_not_activated_by_image(self):
        dockerfile = (ROOT / "docker/presets/models/tfs/Dockerfile").read_text()
        for setting in (
            "RUNAI_STREAMER_EXPERIMENTAL_AZURE_CACHE_ENABLED",
            "RUNAI_STREAMER_EXPERIMENTAL_AZURE_CACHE_LIB",
            "KAITO_RACER_ENDPOINT",
            "LD_PRELOAD",
        ):
            self.assertNotIn(setting, dockerfile)
        requirements = (
            (ROOT / "presets/workspace/dependencies/requirements.txt")
            .read_text()
            .splitlines()
        )
        self.assertIn("runai-model-streamer==0.17.1", requirements)
        self.assertIn("runai-model-streamer-azure==0.17.1", requirements)


if __name__ == "__main__":
    unittest.main(verbosity=2)

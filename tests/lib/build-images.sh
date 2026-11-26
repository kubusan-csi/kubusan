#!/bin/bash
# SPDX-License-Identifier: Apache-2.0

__build_images() {
    __log_cyan "Building KubuSAN image (localhost/kubusan/kubusan:test)..."
    podman image build -t localhost/kubusan/kubusan:test "${repo_root}"

    __log_cyan "Building test image (localhost/kubusan/test:test)..."
    podman image build -t localhost/kubusan/test:test "${repo_root}/tests/t-data/test-image"
}
export -f __build_images

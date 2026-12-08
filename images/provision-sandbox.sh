#!/bin/sh
# installs the base sandbox tools on ubuntu. run as root, once per image, by
# Dockerfile.sandbox-26.04 for the docker image and by the lxd driver on a
# fresh ubuntu instance so both sandboxes carry the same tools.
#
# no harness cli is installed here: pats places the clis a sandbox's agents
# need when composing the sandbox image (docs/spec/harness-images.md).
set -eu

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    git \
    nodejs \
    npm \
    python3 \
    ripgrep
apt-get clean
rm -rf /var/lib/apt/lists/*

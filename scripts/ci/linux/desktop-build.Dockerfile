# Reproducible Ubuntu 22.04 (glibc 2.35, pre-t64) build environment for WindShare's
# Linux desktop packages so produced .deb and .tar.gz binaries run across Ubuntu 22.04+,
# Debian 12+, and newer distributions without inheriting newer runner glibc or t64 names.
FROM ubuntu:22.04

ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get -o Acquire::Retries=5 update && apt-get -o Acquire::Retries=5 install -y --no-install-recommends \
    build-essential \
    ca-certificates \
    dpkg-dev \
    git \
    libfontconfig1-dev \
    libfreetype-dev \
    libvulkan1 \
    libxcb1-dev \
    libxkbcommon-dev \
    libxkbcommon-x11-dev \
    pkg-config \
    python3 \
    && rm -rf /var/lib/apt/lists/*

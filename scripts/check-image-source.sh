#!/usr/bin/env bash
set -euo pipefail

# check-image-source.sh — 确认 prebuilt 镜像要复用二进制来自本次构建。
# 用法: check-image-source.sh <expected-version> [expected-commit]
#
# Dockerfile 的 prebuilt 阶段直接 COPY build/yigate-linux-amd64，不会重新编译。
# 若 ci-build.sh 本次没有产出该文件（例如平台清单不含 linux/amd64），build/
# 里会残留上一次的二进制，docker build 会静默把它打进镜像，发出跑着旧代码的
# 版本。这里在构建镜像前拦一道：二进制存在、版本戳匹配、二进制自报版本一致。

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
EXPECTED_VERSION="${1:-}"
EXPECTED_COMMIT="${2:-}"
STAMP="${REPO_ROOT}/build/.image-source"
BINARY="${REPO_ROOT}/build/yigate-linux-amd64"

if [[ -z "${EXPECTED_VERSION}" ]]; then
  echo "用法: $0 <expected-version> [expected-commit]" >&2
  exit 1
fi

if [[ ! -f "${BINARY}" ]]; then
  echo "error: ${BINARY} 不存在；镜像复用需要 ci-build.sh 先产出 linux/amd64 二进制" >&2
  exit 1
fi

if [[ ! -f "${STAMP}" ]]; then
  echo "error: 缺少 ${STAMP}；无法确认二进制来自本次构建，拒绝用它构建镜像" >&2
  exit 1
fi

stamped_version="$(sed -n 's/^version=//p' "${STAMP}" | head -n1)"
if [[ "${stamped_version}" != "${EXPECTED_VERSION}" ]]; then
  echo "error: build/ 中的二进制版本为 ${stamped_version:-<空>}，本次构建为 ${EXPECTED_VERSION}" >&2
  echo "       这是上一次构建的残留产物，直接用于镜像会发出旧代码。" >&2
  exit 1
fi

if [[ -n "${EXPECTED_COMMIT}" ]]; then
  stamped_commit="$(sed -n 's/^commit=//p' "${STAMP}" | head -n1)"
  if [[ "${stamped_commit}" != "${EXPECTED_COMMIT}" ]]; then
    echo "error: build/ 中的二进制 commit 为 ${stamped_commit:-<空>}，本次构建为 ${EXPECTED_COMMIT}" >&2
    exit 1
  fi
fi

# 版本戳只是本脚本写的文本，再向二进制本身确认一次：带 -ldflags 的构建会把
# 版本写进 main.version，`--version` 的输出是第一道可信来源。
if ! reported="$("${BINARY}" --version 2>/dev/null | head -n1)"; then
  echo "error: 无法执行 ${BINARY} --version 读取版本" >&2
  exit 1
fi
if [[ "${reported}" != *"${EXPECTED_VERSION}"* ]]; then
  echo "error: 二进制自报版本与本次构建不一致: ${reported}" >&2
  echo "       期望包含 ${EXPECTED_VERSION}" >&2
  exit 1
fi

echo "image source verified: ${EXPECTED_VERSION} (${reported})"

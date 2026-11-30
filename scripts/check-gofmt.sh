#!/usr/bin/env bash
set -euo pipefail

# check-gofmt.sh — Go 代码必须通过 gofmt 检查。
# 用法: check-gofmt.sh [目录，默认为 src]
#
# golangci-lint 未启用 gofmt/gofumpt，CI 其余环节也不检查格式，
# 于是格式漂移只会在本地 `gofmt -l` 时暴露。这里补一道显式门禁。

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TARGET="${1:-${REPO_ROOT}/src}"

GO_BIN="${GO:-go}"
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
  for candidate in /usr/local/go/bin/go /opt/toolchain/go/bin/go; do
    if [[ -x "${candidate}" ]]; then
      GO_BIN="${candidate}"
      break
    fi
  done
fi

# gofmt 随 Go 工具链分发，路径与 go 相同。
GOFMT="$(dirname "$(command -v "${GO_BIN}")")/gofmt"
if [[ ! -x "${GOFMT}" ]]; then
  GOFMT="gofmt"
fi

unformatted="$("${GOFMT}" -l "${TARGET}" 2>&1 || true)"
if [[ -n "${unformatted}" ]]; then
  echo "error: 以下文件未通过 gofmt，请执行 gofmt -w 后重新提交:" >&2
  echo "${unformatted}" >&2
  exit 1
fi

echo "gofmt clean: ${TARGET}"

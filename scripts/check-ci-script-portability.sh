#!/usr/bin/env bash
set -euo pipefail

# check-ci-script-portability.sh — 校验 .cnb.yml 的内联 script 只用 POSIX sh 语法。
# 用法: check-ci-script-portability.sh [配置文件，默认 .cnb.yml]
#
# CNB 的内联 script 由 /bin/sh 执行，在 Debian 系 runner 上 /bin/sh 是 dash。
# bash 专有语法（数组、[[ ]]、(( ))、local、pipefail……）在 dash 下不是“行为
# 差异”而是**语法错误**：整段脚本立刻退出，且报错只有一行
# `sh: 5: Syntax error: "(" unexpected`，看不出是哪条门禁没跑。
#
# 这不是假设：v0.8.0-beta4 的正式发布就死在 ship/docker 的
# `BUILD_ARGS=(...)` 上，check-image-source.sh 明明已经通过，后面的
# docker build / 冒烟 / push 一条都没执行，构建才刚进入发布阶段就结束了。
#
# 需要 bash 时写成 `script: bash scripts/xxx.sh`，把逻辑放进脚本文件。

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CONFIG="${1:-${REPO_ROOT}/.cnb.yml}"

if [[ ! -f "${CONFIG}" ]]; then
  echo "error: 找不到 ${CONFIG}" >&2
  exit 1
fi

status=0
line_no=0
# 解析出的每段内联脚本，逐段检查。
while IFS= read -r line; do
  line_no=$((line_no + 1))
  # 去掉首尾空白，便于判断是否整行注释。
  trimmed="${line#"${line%%[![:space:]]*}"}"

  case "${trimmed}" in
    '#'* | '') continue ;;
  esac

  # 数组赋值: NAME=(...)
  if [[ "${trimmed}" =~ ^[A-Za-z_][A-Za-z0-9_]*=\( ]]; then
    echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 bash 数组赋值，dash 下是语法错误" >&2
    echo "       ${trimmed}" >&2
    status=1
  fi

  # 数组展开: ${arr[@]} / ${arr[*]}
  if [[ "${trimmed}" =~ \$\{[A-Za-z_][A-Za-z0-9_]*\[[@*]\]\} ]]; then
    echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 bash 数组展开，dash 不支持" >&2
    echo "       ${trimmed}" >&2
    status=1
  fi

  # [[ ]] / ]] 条件表达式
  if [[ "${trimmed}" =~ (^|[^[:alnum:]_])\[\[|\]\] ]]; then
    echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 [[ ]]，dash 只支持 [ ]" >&2
    echo "       ${trimmed}" >&2
    status=1
  fi

  # (( )) 算术命令（排除 POSIX 的 $(( )))
  if [[ "${trimmed}" =~ (^|[^\$])\(\( ]]; then
    echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 (( )) 算术命令，dash 不支持" >&2
    echo "       ${trimmed}" >&2
    status=1
  fi

  # bash 内建命令 / 关键字
  for kw in local declare typeset source function; do
    if [[ "${trimmed}" =~ ^${kw}[[:space:]] ]]; then
      echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 bash 内建 ${kw}，dash 下不可用" >&2
      echo "       ${trimmed}" >&2
      status=1
    fi
  done

  # set -o pipefail 与其它 bash 专有选项
  if [[ "${trimmed}" == *"pipefail"* && "${trimmed}" != '#'* ]]; then
    echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 pipefail，dash 不支持" >&2
    echo "       ${trimmed}" >&2
    status=1
  fi

  # here string 与进程替换
  if [[ "${trimmed}" =~ \<\<\<|\<\(|\>\( ]]; then
    echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 here string 或进程替换，dash 不支持" >&2
    echo "       ${trimmed}" >&2
    status=1
  fi

  # ANSI-C 引号 $'...' 与 ${var//pattern}
  if [[ "${trimmed}" =~ \$\'|\$\{[A-Za-z_][A-Za-z0-9_]*/ ]]; then
    echo "error: ${CONFIG}:${line_no}: 内联 script 使用了 bash 专有展开（\$'...' 或 \${var/...}）" >&2
    echo "       ${trimmed}" >&2
    status=1
  fi
done < "${CONFIG}"

if [[ ${status} -eq 0 ]]; then
  echo "OK: ${CONFIG} 的内联 script 均为 POSIX sh 兼容写法"
fi
exit "${status}"

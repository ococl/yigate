# 贡献指南

感谢你关注 YiGate。本指南说明如何本地开发、提交规范与发布流程。

## 项目边界

YiGate 是 **合规、轻量、可运维** 的统一代理网关。我们 **明确不接受** 任何混淆协议、流量伪装、非合规隧道 / 传输方式相关的功能或代码。提交涉及此类需求的 PR 将不会被合并。

## 开发环境

- Go 1.27.4+（`src/go.mod` 要求 go 1.27.0 / toolchain go1.27.4；依赖安装优先使用 `GOPROXY=https://goproxy.cn,direct`）
- Node 26.13.0（仅前端 `web/`，见 `.nvmrc` 与 `web/package.json` 的 `engines`）
- 推荐在 Linux 下进行透明代理（TPROXY）相关开发

### 后端

```bash
cd src
GOPROXY=https://goproxy.cn,direct go mod download
GOPROXY=https://goproxy.cn,direct go build -o yigate .
./yigate -config data/config.yml run
```

### 前端（独立项目）

```bash
cd web
npm ci           # 按 package-lock.json 安装（Node 版本见 .nvmrc）
npm run dev      # 开发服务器，代理 /api 到 127.0.0.1:8890
npm run build    # 输出到 web/dist/
```

前端改动若要进入二进制，执行 `make web-embed`：它会构建前端、通过
`web/scripts/embed-dist.mjs` 生成 gzip 资源到 `src/proxy/webui_dist/`，再供 `go:embed` 使用。
`make build` 已包含这两步。`webui_dist/` 下只有 `PLACEHOLDER.md` 被跟踪，构建产物全部被忽略，
工作区保持干净，无需手工还原占位页。

## 代码约定

- 改动在当前工作区原地完成，避免无关重构；保持 PR 小而聚焦。
- 优先复用既有模块（路由、上游、DNS、审计），避免重复实现。
- Go 代码通过 `go vet ./...` 与 `gofmt` 检查。
- 监听 / socket 选项等平台差异，使用 build tag 拆分文件（如 `server_unix.go` / `server_windows.go`），勿在单一文件中用 `runtime.GOOS` 绕过。
- 不要提交真实代理密码、管理 Token、上游账号或私有地址；凭据一律通过 `${ENV_VAR}` 注入。

## 测试要求

- 修改后端后运行：

  ```bash
  cd src && GOPROXY=https://goproxy.cn,direct go test ./...
  ```

- 仅改动 `src/proxy` 时至少运行 `go test ./proxy`；涉及配置、启动、热加载或管理接口时运行全部测试。
- 前端：`cd web && npm run type-check && npm test && npm run build`。
- 管理页面或登录流程改动需运行真实浏览器 E2E：

  ```bash
  make web-e2e-install   # 首次安装 Chromium
  make web-e2e
  ```

- 协议入口改动需覆盖 HTTP、CONNECT、SOCKS5 三类路径；路由改动补充 `router` / `route_cache` / `socks5h` 测试；上游改动关注优先级、权重、健康检查与指定上游白名单。

## 提交规范

采用 Conventional Commits，消息使用 **英文** 类型前缀，描述正文可用中文：

- `feat:` 新功能
- `fix:` 缺陷修复
- `refactor:` 重构（不含行为变化）
- `docs:` 文档
- `test:` 测试
- `chore:` 构建 / 工具 / 杂项

示例：

```
fix: 修复热加载时监听地址切换导致的 address already in use

refactor: 将默认配置路径从 config/ 迁移到 data/config.yml
```

提交信息应说明 **为什么** 改，而非仅描述改了什么。

## CI 通道与门禁

CNB（`.cnb.yml`）是**唯一**的构建与发布通道，GitHub 仅作为代码与产物的镜像仓库，
不运行任何自动 CI（`.github/workflows/ci.yml` 只保留 `workflow_dispatch` 手动排查入口，
其 `matrix` 仍被 `scripts/check-platforms-sync.sh` 用于平台清单一致性校验）。

CNB 的各条流水线通过 `scripts/check-release-gates.sh`、`scripts/check-release-configs.sh` 和
`scripts/check-platforms-sync.sh` 复用同一套检查，避免门禁漂移。

| 门禁 | CNB PR | CNB Beta | CNB 正式 |
| --- | --- | --- | --- |
| `go vet` / `go test` / `-race` | 是 | 是 | 是 |
| 覆盖率 ≥ 72%（`scripts/check-coverage.sh`） | 是 | 是 | 是 |
| `gofmt`（`scripts/check-gofmt.sh`） | 是 | 否 | 是 |
| `golangci-lint` / `govulncheck` | lint | 否（漏洞扫描由正式流水线承担） | 是 |
| 前端 `type-check` / `npm audit` / `vitest` | 是 | 是 | 是 |
| Playwright E2E | 否 | 否（仅本地 `make web-e2e`） | 否（仅本地 `make web-e2e`） |
| 发布门禁（版本/工作区/tag） | 否 | 是 | 是 |
| 内联脚本可移植性（`scripts/check-ci-script-portability.sh`） | 是 | 是 | 是 |
| 配置安全 / 平台清单 / SBOM | 前两者 | 前两者 | 全量 |
| 镜像可复用性 + 启动冒烟 | — | 是 | 是 |
| 同步到 GitHub 镜像 | 否 | 仅代码 | 代码 + 标签 + Release + 附件 |

正式发布执行 `scripts/release.sh` 或 `.cnb.yml` 的 `v*` 流水线，二者共用发布门禁：
版本号格式、工作区干净、以及正式版 `v<version>` tag 必须指向 HEAD。
平台清单的唯一权威来源是 `scripts/platforms.sh`，`ci.yml` 与 `build.ps1` 由
`check-platforms-sync.sh` 校验一致性，新增平台时三处需同步修改。

镜像环节另有两道检查，都直接决定是否能发布：

- `scripts/check-image-source.sh`：`prebuilt` 阶段是 `COPY build/yigate-linux-amd64`
  而非重新编译，若 `ci-build.sh` 本次没产出该文件（例如平台清单不含 `linux/amd64`），
  `build/` 里会残留上次的二进制，`docker build` 会静默把它打进镜像。该脚本比对
  `build/.image-source` 版本戳与实际二进制的 `--version` 输出，不一致直接失败。
- `scripts/check-image-smoke.sh`：起一个临时容器（只读根 + tmpfs 挂载 data/logs），
  轮询匿名 `/health` 直到返回 `UP`，超时或容器退出即失败。冒烟在 `docker push`
  之前执行，启动不了的镜像不会进入仓库。

镜像的 OCI 标签（`org.opencontainers.image.*`）由 `docker build --build-arg` 注入；
`Dockerfile` 里的 `ARG` 默认值是 `dev`/`unknown`，不传会导致标签与镜像内二进制版本
不一致。新增发布任务时不要漏掉这三个 build-arg。

### 内联 `script` 只能写 POSIX sh

`.cnb.yml` 里的内联 `script` 由 `/bin/sh` 执行，在 runner 上是 **dash**，不是 bash。
bash 专有语法在这里不是"行为差异"而是**语法错误**：整段脚本立即退出，报错只有
`sh: N: Syntax error: "(" unexpected`，看起来像是某条门禁"没跑"。

`v0.8.0-beta4` 的正式发布就栽在这上面——`ship/docker` 里的 `BUILD_ARGS=(...)` 让
`docker build`、镜像冒烟与 `docker push` 全部没有执行，Release 建在了没有镜像的状态。

- 需要 bash 能力时，把逻辑写进 `scripts/*.sh`（首行 `set -euo pipefail`），
  用 `script: bash scripts/xxx.sh` 调用。
- 传多个参数用 `set -- a b c` 加 `"$@"`，不要用数组。
- `scripts/check-ci-script-portability.sh` 会在 PR / Beta / 正式版门禁中拦住同类写法。

## PR 流程

1. 从 `main` 或 `dev` 切出特性分支。
2. 完成开发与测试，确保 `go vet` 与测试通过。
3. 提交到 `main` / `dev` 的 PR 会触发 CNB 的 `pr-check`（lint + test），未通过不予合并。
4. 在 PR 描述中说明动机、改动范围与验证方式。

## 发布

- Beta 版由 `main` 分支推送自动构建（详见 `VERSIONING.md`）。
- 正式版由 `vX.Y.Z` 标签推送触发，请先确认测试与 changelog 就绪。
- 发布构建脚本：`./scripts/release.sh X.Y.Z`；平台清单见 `scripts/platforms.sh`。
- 正式发布与 CI 产物统一由 `scripts/ci-build.sh` 编译、打包、生成 SBOM 和校验和。

## 行为准则

保持尊重与专业。对合规边界有疑问时，优先选择“不实现非合规能力”。

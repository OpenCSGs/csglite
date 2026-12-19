# 打包与发布

CSGLite 在 GitHub 推送 `v*` tag 后由 GitHub Actions 自动测试、打包并创建 GitHub Release，随后把 tag、发布说明、相同资产以及 `install.sh` / `install.ps1` 同步到 Scion（`OpenCSG-Community/csglite`）。本地 `make package` + `scripts/push.sh` 保留为手动补发流程。GoReleaser 仍用于本地 snapshot 验证和额外系统包构建，但不再负责 Homebrew tap 发布。

## 支持的分发形式

| 分发方式 | 平台 | 文件/命令 |
|---------|------|-----------|
| 一键安装脚本 | Linux / macOS | `curl -fsSL https://hub.opencsg.com/csghub-lite/install.sh \| sh` |
| Homebrew | macOS | `brew tap opencsgs/csglite https://github.com/OpenCSGs/csglite && brew install opencsgs/csglite/csghub-lite` |
| tar.gz | macOS / Linux | GitHub Releases |
| zip | Windows | GitHub Releases |
| deb | Debian / Ubuntu | GitHub Releases |
| rpm | RHEL / CentOS / Fedora | GitHub Releases |
| 源码编译 | 全平台 | `make build` |

## 本地构建

```bash
# 构建当前平台
make build

# 构建全平台
make build-all

# 打包发布产物
make package
```

`make build`、`make build-all` 与 `make package` 都会先构建 `web` 并同步到 `internal/server/static`，确保发布二进制内嵌 Web UI。`make package` 还会额外生成 `dist/checksums.txt`，供 Homebrew formula 和发布校验复用。

## 版本号

版本号通过 `git tag` 管理，并在构建时注入二进制：

```bash
git tag v0.1.0
git push origin v0.1.0
```

未打 tag 的本地开发构建默认显示为 `dev`。

## 推荐发布流程

```bash
# 1. 确保测试通过并推送代码
make test
git push origin main

# 2. 创建并推送发布 tag；GitHub Actions 会自动打包并创建 Release
git tag v0.1.0
git push origin v0.1.0
```

说明：

- `.github/workflows/release.yml` 会测试 tag 对应提交、执行 `make package`，再用 GitHub `release` environment 里的 Developer ID 证书给 macOS 二进制签名，校验 checksums，并上传 macOS、Linux、Windows 资产。GitHub 和 Scion 收到的是同一份已签名压缩包。
- Workflow 会根据上一个 tag 之后的非 merge commit 生成初始 bullet；发布后应检查并按用户可见变更整理。
- 推送到 GitHub `main` 后，`.github/workflows/sync-scion.yml` 会用 `scion-sync` environment 同步 Scion `main`。
- `sync-scion` job 使用 GitHub Actions 的 `scion-sync` environment 及其 `SCION_TOKEN` secret，自动同步 tag、Release、资产和 `install.sh` / `install.ps1`。
- 手动补发 Scion 时，从 tag 的干净工作树执行 `make package`，再运行 `./scripts/push.sh --skip-github --skip-build --tag v0.1.0 --notes-file /tmp/csghub-lite-v0.1.0-notes.md`。
- `scripts/push.sh` 会将本地 `dist/` 下的发布包上传到 GitHub Release 和 Scion Release（同时上传 `install.sh` / `install.ps1`）。
- 新建 release 必须传入 `--notes-file`，且文件需要包含明确的用户可见变更 bullet，不能只写 `Full Changelog`。
- Scion 上传会自动从 `local/secrets.env` 读取 `SCION_TOKEN`（如果环境变量未设置）。
- 如果你希望仓库中的 `Formula/csghub-lite.rb` 始终指向“最新正式版”，请在发布完成后提交该文件的更新。

macOS 命令行包必须带 Developer ID 签名。未签名的二进制在 macOS 上访问局域网会被系统拒绝。证书放在 GitHub 仓库 `OpenCSGs/csglite` 的 Environment `release` 里，不进仓库。值与 `OpenCSGs/csglite-client` 的 `release` environment 相同。

Environment secrets：

| 名称 | 内容 |
| --- | --- |
| `APPLE_CERTIFICATE` | Developer ID Application `.p12` 的 base64 |
| `APPLE_CERTIFICATE_PASSWORD` | 该 `.p12` 的密码 |

Environment variables：

| 名称 | 内容 |
| --- | --- |
| `APPLE_SIGNING_IDENTITY` | `Developer ID Application: Beijing OpenCSG Technology Co., Ltd. (3S93B6Z434)` |
| `APPLE_TEAM_ID` | `3S93B6Z434` |

`sign-macos` job 在 macOS runner 上对 `darwin-arm64` 和 `darwin-amd64` 压缩包内的 `csghub-lite` 执行 `codesign`（hardened runtime、timestamp），然后才创建 GitHub Release 并同步到 Scion。不要给这个 Environment 加 required reviewers，否则 tag 发布会停在等待审批。

## AI App OSS 镜像

CSGLite 内置的 AI 应用安装脚本默认读取 StarHub OSS 上的版本化镜像。镜像同步脚本位于 `scripts/sync-ai-app-oss.sh`，会自动读取 `local/secrets.env` 中的 `STARHUB_OSS_*` 配置。

支持的应用：

| 应用 | 来源 | 同步命令 |
|------|------|--------|
| claude-code | Anthropic GCS | `./scripts/sync-ai-app-oss.sh --app claude-code` |
| open-code | GitHub: anomalyco/opencode | `./scripts/sync-ai-app-oss.sh --app open-code` |
| codex | GitHub: openai/codex | `./scripts/sync-ai-app-oss.sh --app codex` |

### 同步工作流

1. **先检查版本是否需要更新**：对比上游版本与镜像版本，避免重复下载。

   ```bash
   # Claude Code
   curl -fsSL https://storage.googleapis.com/claude-code-dist-86c565f3-f756-42ad-8dfa-d59b1c096819/claude-code-releases/latest
   curl -fsSL https://opencsg-public-resource.oss-cn-beijing.aliyuncs.com/claude-code-releases/latest
   
   # GitHub releases (open-code, codex)
   gh release view --repo anomalyco/opencode --json tagName --jq '.tagName'
   gh release view --repo openai/codex --json tagName --jq '.tagName'
   ```

2. **逐个同步应用**：每个应用下载需要几分钟，建议单独同步以避免超时。

   ```bash
   source ~/.myshrc  # 加载代理用于外网下载
   
   ./scripts/sync-ai-app-oss.sh --app claude-code
   ./scripts/sync-ai-app-oss.sh --app open-code
   ./scripts/sync-ai-app-oss.sh --app codex
   ```

3. **版本一致则跳过**：如果镜像的 `latest` 与上游版本一致，无需重新同步。

### 镜像结构

每个应用遵循统一的版本化布局：

```text
<app>-releases/latest
<app>-releases/<version>/manifest.json
<app>-releases/<version>/<platform>/<binary>
```

### 同步指定版本

同步指定版本但不改写 `latest`：

```bash
./scripts/sync-ai-app-oss.sh --app claude-code --version 2.1.90 --no-update-latest
```

### 切换测试镜像

如需临时切换测试镜像，可在安装前设置环境变量：

- `CSGHUB_LITE_CLAUDE_DIST_BASE_URL`
- `CSGHUB_LITE_OPEN_CODE_DIST_BASE_URL`
- `CSGHUB_LITE_CODEX_DIST_BASE_URL`

## Scion 补发

如果某个版本已经发到了 GitHub，但 Scion 资产缺失，可以先把 release 文件拉回本地再补发：

```bash
gh release download v1.0.15 --repo OpenCSGs/csglite -D dist/
./scripts/push.sh --skip-github --skip-build --skip-scion-git --tag v1.0.15 --notes-file /tmp/notes.md
```

## 安装脚本

主安装入口保持不变：

```bash
curl -fsSL https://hub.opencsg.com/csghub-lite/install.sh | sh
```

`scripts/install.sh` 会自动检测 OS 和 CPU 架构，优先从 Scion（CN）/ GitHub（INTL）下载最新稳定版 `csghub-lite`，并在需要时从 Scion（`OpenCSG-Community/llama-cpp`）/ GitHub 安装或升级 `llama-server`。

macOS 上，安装脚本会优先选择当前 `PATH` 中可写的目录（例如 `/opt/homebrew/bin`）；如果没有合适的目录，则回退到 `~/bin`，并自动写入 shell 配置，尽量避免 `sudo`。

指定版本安装：

```bash
CSGHUB_LITE_VERSION=v0.1.0 curl -fsSL https://hub.opencsg.com/csghub-lite/install.sh | sh
```

## Homebrew Formula

Homebrew 现在是 repo 内维护的额外入口，主要面向 macOS。主仓库本身充当自定义 tap，不依赖独立的 `homebrew-tap` 仓库，也不需要向 Homebrew 上传二进制文件。

Linux 的正式安装文档仍以 `install.sh`、release 压缩包和 `deb/rpm` 为主。

- Formula 文件位于 `Formula/csghub-lite.rb`
- 更新脚本位于 `scripts/update-homebrew-formula.sh`
- 该脚本读取 `dist/checksums.txt`，将当前 release 的 URL 和 SHA256 写回 formula

用户先把主仓库 tap 进 Homebrew，再安装对应 formula：

```bash
brew tap opencsgs/csglite https://github.com/OpenCSGs/csglite
brew install opencsgs/csglite/csghub-lite
```

## GoReleaser 与 CI

- `.goreleaser.yml` 继续定义 archive、checksum、nfpm 和 GitHub release 相关配置
- `make release-snapshot` 可在本地验证 GoReleaser 输出
- `.github/workflows/release.yml` 是正式 GitHub 发布入口；推送 `v*` tag 后自动执行 `make package`、签名 macOS 二进制并创建 Release
- `sync-scion` job 在 GitHub Release 成功后自动调用 `scripts/push.sh` 同步 Scion

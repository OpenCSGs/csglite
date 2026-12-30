# CSGLite 文档

CSGLite 是一个轻量级的本地大语言模型运行工具，基于 [CSGHub](https://hub.opencsg.com) 平台的模型生态。

## 文档目录

### 快速上手

- [安装指南](getting-started/installation.md) — 多种安装方式：一键脚本、Homebrew（主要面向 macOS）、源码编译
- [快速入门](getting-started/quickstart.md) — 5 分钟上手：搜索、下载、对话、启动 API

### CLI 命令参考

- [命令总览](cli/overview.md) — 所有命令一览表
- [run](cli/run.md) — 自动下载并交互对话
- [chat](cli/chat.md) — 与本地模型交互对话
- [serve](cli/serve.md) — 前台启动 REST API 服务
- [start](cli/start.md) — 后台启动 API 服务
- [restart](cli/restart.md) — 重启后台 API 服务
- [pull](cli/pull.md) — 下载模型
- [list](cli/list.md) — 列出本地模型
- [show](cli/show.md) — 查看模型详情
- [ps](cli/ps.md) — 查看运行中的模型
- [stop](cli/stop.md) — 停止后台服务或运行中的模型
- [rm](cli/rm.md) — 删除本地模型
- [search](cli/search.md) — 搜索 CSGHub 模型
- [login](cli/login.md) — 设置访问令牌
- [config](cli/config.md) — 配置管理
- [runtime](cli/runtime.md) — 查看/升级本地 Python 运行时（image/ASR/TTS）
- [license](cli/license.md) — 企业版 License 查看、校验、安装与删除
- [cluster](cli/cluster.md) — 局域网算力集群：创建 / 加入、邀请、成员、模型分布、调度解释

### REST API 参考

- [API 总览](api/overview.md) — 端点列表与通用说明
- [Chat 对话接口](api/chat.md) — `POST /api/chat`
- [Generate 生成接口](api/generate.md) — `POST /api/generate`
- [模型管理接口](api/models.md) — tags / show / pull / delete / ps / stop

### 使用指南

- [配置说明](guides/configuration.md) — 配置文件与私有化部署
- [环境变量参考](guides/environment-variables.md) — 运行时、推理、安装器和 AI Apps 的全部环境变量
- [小智 Docker 应用](guides/xiaozhi.md) — Docker 前置条件、模型配置、数据目录与维护
- [模型格式](guides/model-formats.md) — GGUF / SafeTensors 格式说明与转换
- [打包与发布](guides/packaging.md) — GoReleaser、Homebrew（主要面向 macOS）、安装脚本
- [架构设计](guides/architecture.md) — 项目结构与模块设计
- [Access Control Roadmap](guides/access-control-roadmap.md) — 用户、团队、OIDC 登录、资源授权及预算管理的分期计划和验收标准
- [决策 API](guides/typed-decisions.md) — 兼容 OpenAI Decisions API 的 `/v1/decisions`：predicate / choice / score 问题返回校准概率，由带 `jev` / `typed-decisions` 标签的模型（如 JEV-9B）在本地提供
- [实时语音 API 设计](guides/realtime-audio-api.md) — 语音合成（已支持的后端与选型判据）、以及 ASR + TTS 全双工、兼容 OpenAI Realtime 的接口设计与分期计划
- [企业版 License 功能门控设计](guides/ee-license-design.md) — 同一仓库、单一二进制，用签名 License 区分 CE / EE 功能：功能注册表、License 格式、后端与前端门控、目录与许可证约定
- [推理引擎可选安装与可插拔设计](guides/inference-engine-install-design.md) — 安装时可选 llama.cpp 或不装推理引擎，`csghub-lite engine` 子命令、`/api/engines`、安装清单，以及后续接入 vLLM / MLX 等引擎的约定与分期计划
- [局域网算力集群设计（EE）](guides/lan-cluster-design.md) — 多台算力盒子安装时指定共享密钥即自动组网（也支持令牌 / 准入码配对）、mTLS 节点间转发，按模型、负载、磁盘与实测吞吐调度请求；会话亲和与故障切换；节点身份与 IP 分离，重启换 IP 自动恢复；以私有化 CSGHub 为内网模型源；CE 2 节点、EE 配额；NVIDIA PAIR 等方案调研与分期计划
- [通用 Docker 容器化推理与多机分布式集群设计及使用说明（EE）](guides/distributed-container-cluster-design.md) — 无 K8s、无需 SSH 互信的 1/2/4/8 节点通用 Docker 推理编排（`vLLM` / `SGLang`），含 EE 门控、零落盘临时 API Key、按轨高速选网与互通预检、5 类镜像源与 4 类模型源高速分发、同起同停与 `boot_id` 自愈、AI Gateway 多组聚合，以及完整安装部署与 CLI/Web UI 快速使用说明
- [公网算力集群使用指南](guides/public-cluster-requirements.md) — 网关与工作节点部署、出站隧道、共享模型和管理 Token 登录；隧道基础见 [实现说明](../ee/cluster/public/README.md)

### 方案与宣传材料归档

- [公网算力集群初期设计草案](guides/public-cluster-design-draft.md) — 保留实现前的需求、拟议契约与验收目标；当前功能以[公网集群使用指南](guides/public-cluster-requirements.md)为准
- [企业算力协同三种部署模式](guides/ee-compute-modes-overview.md)（[HTML](guides/ee-compute-modes-overview.html)、[PDF](guides/ee-compute-modes-overview.pdf)）— 2026-11-13 宣传材料快照，包含公网入口、内网协同和 CSGHub 算力共享架构图；公网能力的规划状态早于当前实现，使用时参照最新指南

# 通用 Docker 容器化推理与多机分布式集群设计（EE）

本文档说明 CSGLite 企业版（EE）中「通用 Docker 容器化推理与 1/2/4/8（任意 N）节点分布式集群」的架构设计、安全边界、多源分发机制、协同编排与自愈状态机，以及与 AI Gateway、Edge 及既有单节点托管部署的兼容关系。

- **定位**：无 Kubernetes、无需节点间 SSH 互信，由 CSGLite 轻量控制面统一编排裸机 Docker 容器直通宿主机 GPU 与高速互联（RoCEv2 / InfiniBand / Ethernet），主力对接 `vLLM` 与 `SGLang` 通用推理镜像，不绑定特定硬件（如 GB10）、不绑定特定模型、不捆绑定制镜像。
- **版本归属**：CSGLite 企业版（EE），核心实现位于 `ee/cluster/`，遵循 [`docs/agent-guidelines/ee-features.md`](../agent-guidelines/ee-features.md) 与 [`ee/README.md`](../../ee/README.md)。
- **前置基础**：节点硬件 / UMA / RDMA / Docker / `boot_id` 探测能力（`NodeCapabilities`）与 `FeatureDistributedCluster`（`feature.lite.distributed_cluster`）。

---

## 1. 控制面与数据面解耦架构

```mermaid
flowchart TB
    Admin["管理员 / CLI / Web UI"] --> Ctrl["CSGLite 控制面 (Master / 外部 macOS 或集群内节点)"]
    Ctrl -->|"mTLS (LAN) / 出站 TLS+yamux 隧道 (公网)"| Head["Head 节点 CSGLite Agent (Rank 0)"]
    Ctrl -->|"mTLS (LAN) / 出站 TLS+yamux 隧道 (公网)"| W1["Worker 节点 1..N-1 CSGLite Agent (Rank 1..N-1)"]

    Head -->|"docker run / stop / inspect / logs"| C0["Head 推理容器 (vLLM / SGLang, 127.0.0.1:port + 内存级临时 API Key)"]
    W1 -->|"docker run / stop / inspect / logs"| C1["Worker 推理容器 (vLLM / SGLang)"]
    C0 <==>|"直通宿主机 GPU + RoCEv2 / InfiniBand / Ethernet (NCCL / Ray)"| C1

    Head -->|"本地回环 OpenAI HTTP Engine (deployment/<id>)"| GW["CSGLite AI Gateway (/ai-gateway/v1) + Edge"]
    GW --> Client["API 客户端 / CSGHub"]
```

核心原则：
1. **零数据面中转**：张量并行（TP）与流水线并行（PP）通信完全由容器直通宿主机 GPU 与高速网卡（RoCEv2 / InfiniBand / Ethernet）走 NCCL / RCCL / Ray / Gloo，绝不经过 CSGLite 控制面隧道。
2. **控制面轻量化**：控制端既可运行在集群内部节点，也可独立运行在外部 macOS / Linux / Windows 管理机上；LAN 模式下经既有 mTLS 证书指纹固定连接编排，公网模式下经既有出站 TLS + yamux 隧道编排。
3. **统一入口复用**：Head 节点（Rank 0）容器就绪后，注册为本机隔离托管引擎 `deployment/<id>`，直接复用现有 `node:<head_uuid>` 转发链路、AI Gateway Provider Pool（支持多组同模型自动合并负载均衡）及 Edge 隧道接入 CSGHub，零改动 `starhub-server`。

---

## 2. 企业版门控与安全边界

### 2.1 License 门控与安全停删
- 复用 `internal/license/features.go` 中的 `FeatureDistributedCluster`（`feature.lite.distributed_cluster`, `Gated: true`, `DefaultValue: true`）以及既有 `QuotaMaxClusterNodes`。
- **HTTP 门控**：仅在 `internal/server/routes.go` 中通过 `s.requireFeature(license.FeatureDistributedCluster)` 门控 5 条写/预检/启动/发布路由：
  - `POST /api/cluster/distributed-deployments/preflight`
  - `POST /api/cluster/distributed-deployments`
  - `PUT /api/cluster/distributed-deployments/{id}`
  - `POST /api/cluster/distributed-deployments/{id}/start`
  - `POST /api/cluster/distributed-deployments/{id}/publish`
- **安全可观测与停删**：以下 5 条只读/停删路由**不门控**，保证 License 过期时管理员仍能查看状态、拉取日志并安全停机拆除容器：
  - `GET /api/cluster/distributed-deployments`
  - `GET /api/cluster/distributed-deployments/{id}`
  - `GET /api/cluster/distributed-deployments/{id}/logs`
  - `POST /api/cluster/distributed-deployments/{id}/stop`
  - `DELETE /api/cluster/distributed-deployments/{id}`
- **后台入口门控**：`boot_id` 自动重启恢复循环在入口处校验 `m.distributedClusterEnabled()`，License 失效后停止自动重拉容器。
- **节点配额拦截**：当 `QuotaMaxClusterNodes` 生效（`limit > 0`）时，预检/创建/启动均校验 `len(spec.Nodes) <= limit` 且集群总节点数不超限，超限返回标准 `403 {"code":"feature_not_licensed", ...}`。
- **监听隔离**：所有 `/api/cluster/distributed-deployments*` 路由仅注册于本地/管理端 `s.routes()`，绝不暴露于公网推理监听 `s.externalAPIRoutes()`（`:11439`）。

### 2.2 最小权限、防注入与零明文落盘
- **Head 回环与一次性内存 API Key**：
  - Head 容器推理服务强制绑定 `--host 127.0.0.1:<serve_port>`，不向局域网暴露未鉴权业务端口；
  - 单次部署在 Head 内存生成 32 字节随机 `InternalAPIKey`，绝不写入 `deployments.json`、`config.json`、日志，也不作为 `docker run` 环境变量或命令行参数（防止泄露到 `docker inspect Config.Env` / `Config.Cmd`）；
  - 通过 `<storage-root>/tmp/sec-<id>-<rand>/key`（`0700` 目录 / `0600` 文件）短时挂载入容器 `/run/csglite-secret/key`，由容器内常量脚本在进程启动瞬间读入局部变量并 `rm -f` 删除；宿主机事件驱动轮询确认消费后立即 `os.RemoveAll`（30s 兜底并在退出/失败时立即清理）；所有聚合与落盘日志均对内部 Key 强制脱敏。
- **零 Shell 注入**：所有容器启动包装使用固定常量 POSIX 脚本 + 位置参数 `"$@"`，严禁拼接用户输入；`ExtraArgs` 禁止覆盖安全与拓扑核心标志（`--host`、`--port`、`--api-key`、`--served-model-name`、`--distributed-executor-backend`、`--nnodes`、`--node-rank`、`--master-addr`、`--master-port`、`--dist-init-addr`、`--headless`、`--model-path`）；`ExtraEnv` 校验键名匹配 `^[A-Za-z_][A-Za-z0-9_]*$`，禁止覆盖 `VLLM_API_KEY` / `SGLANG_API_KEY` / `CSGLITE_*`，值禁止含 `\r`/`\n`/`\x00`。
- **最小容器权限**：
  - NVIDIA GPU 默认 `--gpus all --ipc host --network host`；
  - AMD ROCm 默认 `--device=/dev/kfd --device=/dev/dri --group-add video --ipc host --network host`；
  - RDMA 优先 `--device=/dev/infiniband --cap-add=IPC_LOCK --ulimit memlock=-1`，仅在部署规格显式开启 `privileged: true` 时附加 `--privileged`。
- **本地目录白名单与防穿越**：
  - `local_path` 仅允许节点配置的 `model_dir` 或节点本地环境变量 `CSGHUB_LITE_DOCKER_MODEL_DIRS` 白名单内目录（不可远程修改）；
  - 经 `filepath.Clean` → `filepath.EvalSymlinks` → `filepath.Rel` 严格拦截 `..` 与符号链接逃逸，并以只读卷 `-v <realPath>:/models:ro` 挂载。
- **自定义源防 SSRF / Tar-Slip**：
  - HTTP 镜像归档与模型源强制校验 `http://` / `https://`（含重定向目标）；tar/gzip/zstd 解压拒绝绝对路径、`..`、逃逸 symlink/hardlink 与设备节点，并受磁盘余量减 `DiskReserveGB` 上限保护。
- **私有源一次性凭据隔离**：
  - `RegistryAuth` 与 `ModelSpec.AuthToken` 在持久化结构中标记 `json:"-"`；控制面仅在内存经加密 mTLS / TLS+yamux 信道下发瞬态传输信封，Worker 使用 `Config.TempDir()` 下临时 `DOCKER_CONFIG` 目录执行一次性 `docker login --password-stdin` 后立即 `os.RemoveAll`，绝不污染宿主机 `~/.docker/config.json` 或写入 `deployments.json`。

---

## 3. 持久化、能力位与存储纪律

- **不新增 `config.json` 键**：保持配置模式单一收敛。
- **向后兼容扩展 `deployments.json`**：在 `<storage-root>/cluster/deployments.json`（保持 `version: 1`）中增量新增 `distributed_owned` 与 `distributed_assignments`（`omitempty`），最多保留 32 条未删除分布式部署记录；旧版节点忽略新字段，新版节点无缝读取旧文件。
- **能力位**：在 `Status` 中新增 `distributed_deployment_capable`（仅当节点具备执行器且 `FeatureDistributedCluster` 生效时为 `true`，未鉴权 `?public=1` 响应绝不暴露）；在线导入/卸载 License 通过 `Manager.OnLicenseChange()` 即时生效。
- **统一存储根**：
  - 容器编译缓存持久化于 `<storage-root>/runtimes/docker-cache/<deployment-id>`（映射 `XDG_CACHE_HOME`、`VLLM_CACHE_ROOT`、`TRITON_CACHE_DIR`、`TORCHINDUCTOR_CACHE_DIR`、`CUDA_CACHE_PATH`）；
  - 节点侧脱敏日志落盘 `<storage-root>/logs/distributed-<id>.log`；
  - 所有 `docker` 与解压子进程均注入 `TMPDIR` / `TMP` / `TEMP` 指向 `Config.TempDir()`（`<storage-root>/tmp`）。

---

## 4. 预检、按轨选网与同组互通实测

在创建、启动或调用 `POST /api/cluster/distributed-deployments/preflight` 时，控制面并发向全组 N 节点发起实时预检，返回逐节点 `pass` / `warn` / `fail` 报告：

1. **成员与授权校验**：节点在线、`state == active`、`distributed_deployment_capable == true`、`capabilities != nil`、满足 `QuotaMaxClusterNodes`、满足 LAN `managed_by` 或 Public Master 归属。
2. **运行时、架构与并行度校验**：Docker 与 GPU 运行时就绪、全组 CPU 架构一致、`TP >= 1`、`PP >= 1`、`TP * PP <= totalGPUs`（`N > 1` 时校验与全组 GPU 拓扑匹配）；`vLLM` 多机 `ray` 模式校验镜像内含 `ray`。
3. **资源防超卖与端口协商**：
   - 磁盘余量校验（含 `DiskReserveGB`）；
   - `N=1` 允许同节点多容器共存，校验剩余内存及同节点活跃容器 `gpu_memory_utilization` 配额总和 `<= 0.95`；`N>1` 防止与已有独占多机任务冲突超卖；
   - `N=1` 仅分配 Head `127.0.0.1:<ServePort>`；`N>1` 协商全组空闲 `DistPort`（Ray 模式额外检查 `[DistPort, DistPort+2]` 与 `[DistPort+10, DistPort+99]`，且固定 `--include-dashboard=false`）。
4. **按轨（Per-Rail）高速选网与 MTU 校验（`N > 1`）**：
   - 基于 `#6` 的 `Capabilities.Network.Interfaces`（`state == "up"` 且含 `ipv4_cidrs`）与 `RDMADevices`（`state == "ACTIVE"` 且 `gid_valid == true`）按 `(网段 CIDR, infiniband > roce > ethernet)` 计算 N 节点公共轨交集；
   - 逐轨校验跨节点 MTU 一致性：优先全组一致的高 MTU 轨（如双轨中一致的 `9000` 轨），若次轨跨节点 MTU 冲突则自动剔除次轨并告警；若全部公共高速轨均跨节点 MTU 不一致则预检失败（`mtu_mismatch`）；RoCE 轨一致但 MTU `< 4096` 或 `rocev2_ipv4_gid == false` 给出明确告警；
   - 严禁自动注入 `NCCL_IB_GID_INDEX`；RoCEv2 注入 `NCCL_IB_ROCE_VERSION_NUM=2` + `NCCL_IB_ADDR_FAMILY=AF_INET`；检测到通用 UMA（`os_baseline.gpu_unified_memory == true`）自动注入安全默认值（可被 `extra_env` 覆盖）。
5. **同组 TCP 互通实测（`N > 1`）**：Head 在选定 `HeadInterconnectIP:0` 打开短暂（5s）Nonce 校验 TCP 探针端口，全部 Workers 并发拨号验证直连可达，阻断跨局域网误编排。
6. **本地目录指纹校验（`local_path`）**：各节点独立校验白名单与快速目录指纹（`config.json`、`model.safetensors.index.json` 及权重/配置文件清单哈希），全组不一致直接拦截。

---

## 5. 多源镜像与模型分发机制

### 5.1 五类 Docker 镜像源
支持 `pull_policy: if_not_present | always | never`，就绪后统一执行 `docker image inspect` 校验架构与节点一致：
1. **公开 Registry** & **私有/局域网 Registry**（`registry`）：优先复用宿主机配置，或以临时 `DOCKER_CONFIG` 执行一次性内存鉴权拉取。
2. **局域网 HTTP/HTTPS 归档地址**（`http_archive`）：流式下载 `.tar` / `.tar.gz` / `.tar.zst` 管道喂给 `docker load` 并校验/补齐镜像标签。
3. **集群节点 Peer 分发**（`peer`）：
   - LAN 模式：优先经源节点同网段高速 IP 走固定指纹 mTLS `GET /cluster/v1/docker-image?ref=<ref>`，源节点通过并发信号量（max 2）流式 `docker save | gzip` 发送，目标节点流式解压 `docker load`，完成后自动成为级联同伴源加速 4/8 机扩散；
   - 公网模式（边缘节点同处局域网）：控制面经公网隧道协调源节点在选定高速 IP 上开启单次任务级临时 TLS 端点（一次性 256-bit Bearer Token + 证书指纹绑定），完成后立即关闭；内网不可直通时明确提示。
4. **本地已有镜像**（`local` 或 `pull_policy: never`）：零网络请求，直接本地校验。

### 5.2 四类模型源与超大文件加固
1. **公开仓库**（`registry`：OpenCSG / HuggingFace / ModelScope）：默认首节点拉取后经高速内网 Peer 级联扩散，内网不可直通时回退各节点并发拉取。
2. **自定义私有或局域网仓库 / 镜像站 / HTTP 地址**（`custom_url`）：支持自定义 Mirror Base URL、HTTP 归档或文件清单地址。
3. **集群指定源节点**（`peer`, `source_node_uuid`）：优先同网段高速 IP 建连；在 `GET /cluster/v1/model-file` 上向后兼容支持 `Range: bytes=<offset>-`（`206 Partial Content` + `Trailer: X-CSGLite-Range-SHA256`），配合接收端 `.part` + `.part.meta` 与可选 `BundleFile.SHA256` 校验及 120s 空闲超时，稳健支撑 >100 GB 单分片与 476 GB 模型；同步支持 `Revision` 对齐与 4/8 机级联扩散。
4. **节点白名单本地目录直挂**（`local_path`）：预检通过后直接只读挂载 `/models:ro`。

---

## 6. 协同状态机、故障识别、重启自愈与网关聚合

- **全生命周期状态机**：`pending` → `preflight` → `pulling_image` → `syncing_model` → `starting`（先启 Head，协调端口就绪后并发起 Workers，按 `ready_timeout_seconds` 默认 30 分钟轮询 Head `127.0.0.1` `/v1/models`）→ `ready`，以及 `stopping` / `stopped` / `failed` / `recovering` / `deleting` / `deleted`。
- **同起同停与零残留**：任意阶段单节点失败/超时/取消立即全组回滚；`stop`/`delete` 对离线节点保留墓碑持续对账；`cluster leave`（LAN 与公网）经 `waitDeploymentUnload` 同步清理本机全部 `csglite.managed=true` 容器。
- **控制面与节点非对称重启**：控制面 `Manager.Stop()` 绝不向远端节点发 `stop`，外部管理机重启后重新对账无感接管；Worker `Manager.Stop()` 清理本机托管容器防止显存泄露。
- **精准故障分类**：识别 `docker inspect .State.OOMKilled`、`OOMKilled`、`cudaErrorLaunchFailure`、`CUDA out of memory`、`Xid 43`、`Xid 31`、`NCCL error`、`Engine core initialization failed`，绝不匹配普通日志中的裸词 `OOM`。
- **`boot_id` 自动恢复**：`ready` 后记录全组 `boot_id`；检测到节点重启后 `boot_id` 变化且 `auto_recover == true` 且 EE 授权有效，执行防抖（15s，最多 3 次指数退避）全组递增 `Generation` 重建。
- **AI Gateway 统一发布**：Head 通过专用 `inference.NewLocalOpenAIEngine`（`disableThinking: false`、`preferAnthropic: false`、`Proxy: nil`）注册为 `deployment/<id>`；`POST /api/cluster/distributed-deployments/{id}/publish` 自动新建或追加合并到同名 `ProviderPool`（单成员 `fixed` 自动升级为 `priority_weight`），实现多组同模型自动负载均衡与 Edge 共享。

---

## 7. 兼容性与滚动升级

- 既有单机托管部署（`/api/cluster/deployments`）、CE 2 节点集群、公网 Worker 边界与 macOS/Windows/Linux 跨平台零回归。
- 集群内未升级旧节点（`distributed_deployment_capable == false`）在 Web UI 向导与预检中清晰置灰提示升级，不影响旧节点继续承担既有单机推理任务。
- 不依赖 `starhub-server` 发版顺序。

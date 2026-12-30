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

在创建、启动或调用 `POST /api/cluster/distributed-deployments/preflight` 时，控制面并发向全组 N 节点发起预检，返回逐节点 `pass` / `warn` / `fail` 报告：

1. **成员与授权校验**：节点在线、`state == active`、`distributed_deployment_capable == true`、`capabilities != nil`、满足 `QuotaMaxClusterNodes`、满足 LAN `managed_by` 或 Public Master 归属。
2. **运行时、架构与并行度校验**：Docker 与 GPU 运行时就绪、全组 CPU 架构一致、`TP >= 1`、`PP >= 1`、`TP * PP <= totalGPUs`（`N > 1` 时校验与全组 GPU 拓扑匹配）；`vLLM` 多机 `ray` 模式校验镜像内含 `ray`。
3. **资源防超卖、实时空闲显存与端口协商**：
   - 磁盘余量校验（含 `DiskReserveGB`）；
   - **节点实时空闲显存校验（`vram_headroom`）**：逐节点结合当前可用显存（GB10 等 UMA 统一内存节点按 `VRAMFree / VRAMTotal`，多卡独立 GPU 节点按单卡最小空闲比例）校验请求的 `gpu_memory_utilization`（未填时按引擎默认值 vLLM `0.90` / SGLang `0.85`），超限时直接拦截并给出建议安全上限（对旧版 Worker 由主控端心跳状态兜底）；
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
1. **公开仓库**（`registry`：OpenCSG / HuggingFace / ModelScope）：控制面下发执行计划时自动注入 `ResolvedModelBaseURL`——OpenCSG 与 ModelScope 统一以主控配置的端点为准（默认 `https://hub.opencsg.com` / `https://modelscope.cn`），HuggingFace 仅在主控显式配置自定义镜像时覆盖；Worker 侧在内存中临时覆盖且不修改本地 `config.json`（跨站覆盖且未传临时 Token 时自动清空原站静态 Token 防泄露）。默认首节点拉取后经高速内网 Peer 级联扩散，内网不可直通时回退各节点并发拉取。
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

---

## 8. 快速使用说明

### 8.1 两种部署形态（按需任选）

| 形态 | 适用场景 | 角色分工 |
|---|---|---|
| **形态 A：外置 Windows / macOS 主控 + Linux 算力节点** | 办公机统一纳管机房 1/2/4/8 台 Linux GPU 节点 | **主控机**（Windows/macOS）：仅运行控制面、Web UI / CLI 与 AI Gateway，**无需 GPU/Docker，本地不缓存镜像和模型**。<br>**算力节点**（Linux）：实际运行 Docker 推理容器与跨机高速互联（RoCEv2 / InfiniBand / 以太网）。 |
| **形态 B：纯 Linux 单机 / 多机自控** | 无独立 Windows/macOS 控制机，直接在 Linux 算力机操作 | 任选 1 台 Linux 节点兼任主控，其余 Linux 节点仅作算力节点；单台 Linux 也可直接自控部署单模型或多容器共存。 |

> **前提**：Linux 算力节点已安装 Docker 与 GPU 透传环境（NVIDIA Container Toolkit / CDI 或 AMD ROCm）；跨机部署建议具备互通的高速内网（如 RoCEv2 / IB / 以太网）。

### 8.2 安装与启动 CSGLite

#### 主控机（Windows / macOS，或形态 B 中的 Linux 主控节点）
1. **安装并确认服务已运行**：
   - 桌面版打开应用即自动启动后台服务（默认 Web UI / API 端口 `:11435`，集群控制端口 `:11438`）；命令行安装完成后也已自动启动，可执行 `csghub-lite ps` 确认；仅在未启动时执行 `csghub-lite start`（前台调试用 `csghub-lite serve`）。
2. **导入企业版（EE）License**（**主控机与所有参与分布式部署的 Linux 节点均需导入**，否则未激活 EE 的节点在向导中会置灰不可选）：
   - **Web UI**：打开 `http://localhost:11435` →「设置 → **License**」→ 导入 `.license` 文件；
   - **CLI**：
     ```sh
     csghub-lite license install /path/to/csglite.license
     ```

#### Linux 算力节点（1 台或多台）
1. **安装 Linux 版 CSGLite**（安装脚本末尾会自动在后台启动服务；仅跑容器化集群时推荐加 `--no-engine`，跳过本地 `llama.cpp` 下载）：
   ```sh
   curl -fsSL https://hub.opencsg.com/csghub-lite/install.sh | sh -s -- --no-engine
   csghub-lite ps   # 确认后台服务已运行，无需再手动执行 serve
   ```
2. **按需配置启动环境变量并重启（可选）**：
   - 若无需直挂宿主机本地目录或改端口，**直接跳过此步**；
   - 若需要允许直挂宿主机已有模型目录（如 `/data/models`）或自定义集群参数，带环境变量重启后台服务即可：
     ```sh
     CSGHUB_LITE_DOCKER_MODEL_DIRS=/data/models csghub-lite restart
     ```
   > **常用可选环境变量**（安全白名单不写入 `config.json`，若需宿主机重启后自动生效，请写入 shell profile 或 systemd 服务配置）：
   > - `CSGHUB_LITE_DOCKER_MODEL_DIRS=/data/models:/mnt/models`：允许 `local_path` 只读直挂的宿主机目录白名单（仅节点本地配置，不可远程修改）；
   > - `CSGHUB_LITE_CLUSTER_ADDR=:11438`：自定义集群 mTLS 监听端口；
   > - `CSGHUB_LITE_CLUSTER_SEEDS=10.x.x.1:11438`：局域网禁用 mDNS 时显式指定种子节点地址。
3. **导入企业版 License**：
   ```sh
   csghub-lite license install /path/to/csglite.license
   ```

### 8.3 组建集群并授权主控管理（一次性配置）

1. **主控创建集群**：
   - **Web UI**：进入「集群」→ 点击「创建集群」；
   - **CLI**：
     ```sh
     csghub-lite cluster create --name my-gpu-cluster
     ```
     命令会输出一次性 Join Token（也可在 Web UI 复制）。
2. **Linux 算力节点加入集群**（二选一）：
   - **Token 加入**（在每台 Linux 节点执行；若局域网禁用 mDNS 或跨子网，追加 `--address <主控IP>:11438`）：
     ```sh
     csghub-lite cluster join <JOIN_TOKEN>
     # 跨网段或无 mDNS 时：
     csghub-lite cluster join <JOIN_TOKEN> --address <主控IP>:11438
     ```
   - **邀请码配对**（适合 Web UI 操作）：在 Linux 节点执行 `csghub-lite cluster code` 获取 8 位配对码（节点 UUID 可在对应机器执行 `csghub-lite cluster status` 查看），在主控 Web UI「集群 → 发现的节点」发起邀请，或执行：
     ```sh
     csghub-lite cluster invite <LINUX_NODE_UUID> <CODE> --address <Linux节点IP>:11438
     ```
3. **节点授权主控管理**（外置主控或多机场景；纯 Linux 本机自控默认已授权）：
   - **Web UI**：在各 Linux 节点的「集群 → 设置 → **本节点管理方式 → 部署控制节点**」中选择当前主控并保存；
   - **无浏览器 SSH 节点（本机直接执行，`<主控节点UUID>` 可在主控机执行 `csghub-lite cluster status` 查看）**：
     ```sh
     curl -X PUT http://127.0.0.1:11435/api/cluster/settings \
       -H "Content-Type: application/json" \
       -d '{"managed_by":"<主控节点UUID>"}'
     ```
4. **验证节点就绪**（在主控执行）：
   ```sh
   csghub-lite cluster status
   csghub-lite cluster capabilities
   ```
   确认参与计算的 Linux 节点显示 `healthy`、`Docker+GPU ready`（多机高速网卡显示 `RDMA ready`）。

### 8.4 配置并部署模型（只需在主控端操作）

节点入群后，镜像拉取、模型下载、跨机同步与容器启停均由主控下发至 Linux 节点后台完成。

#### 方式一：Web UI 容器推理部署向导（推荐）
打开主控 Web UI `http://localhost:11435` →「集群」→「分布式集群」→ 点击 **`+ 新建容器部署`**：

1. **第 1 步 — 节点与拓扑**
   - 填写**部署名称**（如 `qwen3-tp2`）；
   - 选择**推理引擎**：`vLLM` 或 `SGLang`（`vLLM` 多机模式默认 `Auto`：单机直启 `vllm serve`，多机自动启用 Ray，也可显式选 `Headless`）；
   - 选择**服务类型**：`Chat / Completion` 或 `Embedding`；
   - 设置**张量并行 `TP`** / **流水线并行 `PP`**（如 2 台单卡机填 `TP=2, PP=1`）；
   - 按顺序勾选参与的 Linux 节点（第 1 个为 `Head Rank 0`，其余为 `Worker`）。
2. **第 2 步 — 引擎镜像与模型**
   - **推理引擎镜像（Docker）**（优先自动带入同引擎历史部署镜像，无历史时 vLLM 默认 `nvcr.io/nvidia/vllm:26.12-py3`、SGLang 默认 `lmsysorg/sglang:latest`，下方支持快捷切换）：
     - `引擎镜像仓库（公有 / 私有）`：填写引擎 Docker 镜像地址与 tag（如双架构国内直连可用 `nvcr.io/nvidia/vllm:26.12-py3` / `26.01-py3`，或 `vllm/vllm-openai:latest`、`lmsysorg/sglang:latest`、私有 Harbor 地址）；私有仓库可填一次性内存凭据（不落盘）。
     - `局域网 HTTP(S) 引擎镜像归档`：填内网 `.tar`/`.tar.gz`/`.tar.zst` 归档 URL，节点流式下载并 `docker load`。
     - `集群节点分发（引擎镜像）`：指定（或自动发现）已有该镜像的集群节点，经高速内网流式分发到其他节点。
     - `节点本地已有引擎镜像（离线）`：直接使用节点本地已有镜像，不联网拉取。
   - **模型信息与来源**（默认优先带入集群已有本地模型，无本地模型时默认 `Qwen/Qwen3-0.6B`）：
     - `公共模型仓库`：选择 `OpenCSG`、`ModelScope` 或 `HuggingFace`（界面同步展示主控统一生效的仓库地址，如 `https://hub.opencsg.com`，并自动覆盖各 Worker），填写仓库名（如 `Qwen/Qwen3-0.6B`、`Qwen/Qwen2.5-0.5B-Instruct`）；若节点已下载过同名模型会自动复用，多机部署时由 1 台拉取后经内网 Peer 级联同步（`1 → 2 → 4 → 8`）到其余节点。
     - `私有 / 局域网模型镜像站或 HTTP 地址`：填自定义内网 Mirror Base URL（默认带入平台默认地址如 `https://hub.opencsg.com`）或 HTTP 归档地址。
     - `集群节点高速同步（模型）`：从指定已有模型的集群节点同步。
     - `节点白名单本地模型目录`：填节点白名单内已有模型绝对路径（如 `/data/models/Qwen3-32B`），只读零拷贝直挂进容器 `/models`。
   - **高级运行时参数（显存告警时自动展开）**：
     - **显存占用比例（`gpu_memory_utilization`）**：界面实时展示已选节点最低可用显存与推荐上限；单机独占可填 `0.6–0.85`；**单机双容器共存**建议按需拆分（如两个容器各 `0.15`–`0.45`，总和 ≤ `0.95`）。
     - **引擎自定义启动参数（`ExtraArgs`）**：Web UI 中用**空格分隔**（如 `--max-model-len 4096 --reasoning-parser qwen3`）；CLI 中用 `--arg` 逐个参数重复传入（`--arg --max-model-len --arg 4096`）。
     - **自定义环境变量（`ExtraEnv`）**：Web UI 中**每行一条 `KEY=VALUE`**（CLI 用 `--env KEY=VALUE`），例如多机剩余显存不均运行 SGLang 时添加 `SGL_DISABLE_TP_MEMORY_INBALANCE_CHECK=1`，或覆盖自动推导的 `NCCL_*` / `GLOO_*`。
3. **第 3 步 — 预检与启动**
   - 点击「执行预检」：并发校验各节点授权、Docker/GPU、节点实时空闲显存、CPU 架构一致、磁盘与显存配额、端口占用，多机时自动按轨优选高速互联子网并执行真实 TCP 互通测试；
   - 预检通过后点击「启动部署」，在列表卡片实时查看各节点镜像/模型同步进度与就绪状态（已停止或失败的部署可在卡片点击「编辑」修改配置后保存或保存并启动）。

#### 方式二：CLI 4 类高频场景命令速查（均在主控机执行）

> - 先通过 `csghub-lite cluster status` 获取各 Linux 节点的 `<NODE1_UUID>`、`<NODE2_UUID>`。
> - 下方镜像地址请按网络与架构选择（`nvcr.io/nvidia/vllm:26.12-py3` / `26.01-py3` 支持 `amd64` / `arm64` 双架构且国内直连可拉；有 Docker Hub 代理/加速也可用 `vllm/vllm-openai:latest`、`lmsysorg/sglang:latest`，或内网私有镜像）。
> - 任一部署命令把 `create` 换成 `preflight` 即可先单独执行预检（`csghub-lite cluster dist preflight ...`），确认无阻断项后再创建。

1. **单 Linux 跑单模型（外置 Windows/macOS 控单 Linux 或纯 Linux 单机相同）**：
   ```sh
   csghub-lite cluster dist create \
     --name qwen25-vllm \
     --engine vllm \
     --image vllm/vllm-openai:latest \
     --model-source registry --artifact-source opencsg --model Qwen/Qwen2.5-0.5B-Instruct \
     --nodes <NODE1_UUID> --tp 1 --gpu-mem 0.35 \
     --arg --max-model-len --arg 4096
   ```
   *(若从 ModelScope 拉取，将 `--artifact-source opencsg` 改为 `--artifact-source modelscope` 即可。)*

2. **单 Linux 双容器共存（如 vLLM + SGLang 同机运行）**：
   在场景 1 基础上继续部署第 2 个模型（系统会自动错开服务端口 `:18000` / `:18001`，并在预检中校验累计显存占比 ≤ `95%`）：
   ```sh
   csghub-lite cluster dist create \
     --name qwen3-sglang \
     --engine sglang \
     --image lmsysorg/sglang:latest \
     --model-source registry --artifact-source opencsg --model Qwen/Qwen3-0.6B \
     --nodes <NODE1_UUID> --tp 1 --gpu-mem 0.35 \
     --arg --context-length --arg 4096 --arg --reasoning-parser --arg qwen3
   ```

3. **2 台（或 4/8 台）Linux 多机分布式并行（`TP=2`，自动选 RoCEv2 / IB / 以太网）**：
   ```sh
   csghub-lite cluster dist create \
     --name qwen-2node-tp2 \
     --engine vllm --vllm-mode auto \
     --image vllm/vllm-openai:latest \
     --model-source registry --artifact-source opencsg --model Qwen/Qwen2.5-0.5B-Instruct \
     --nodes <NODE1_UUID>,<NODE2_UUID> --tp 2 --gpu-mem 0.25 \
     --arg --max-model-len --arg 4096
   ```
   *(说明：`--model-source registry` 在多机部署时，会自动由 1 台节点下载模型后经高速内网 Peer 级联同步（`1 → 2 → 4 → 8`）给其余节点；Docker 镜像默认按 `--image-source registry` 各节点拉取或复用本地缓存，若希望由已有镜像的节点经内网流式分发给其余节点，指定 `--image-source peer` 即可。)*

4. **直挂宿主机已有大模型与本地镜像（零下载、零拷贝）**：
   ```sh
   csghub-lite cluster dist create \
     --name local-large-model \
     --engine vllm \
     --image vllm/vllm-openai:latest --image-source local --pull-policy never \
     --model-source local_path --local-path /data/models/Qwen3-32B \
     --nodes <NODE1_UUID> --tp 1 --gpu-mem 0.6 \
     --arg --max-model-len --arg 8192 --arg --trust-remote-code
   ```

### 8.5 发布到 AI Gateway 与发起推理

1. **发布模型服务**（Web UI 点击部署卡片「发布到 AI Gateway」，或 CLI）：
   ```sh
   csghub-lite cluster dist publish <DEPLOYMENT_ID> --service-model my-qwen
   ```
   > 若将多个部署组发布到**同一个 `--service-model`**，会自动合并为负载均衡 Provider Pool（`merged: true`）。

2. **通过主控机 OpenAI 兼容接口调用推理**（支持非流式与 `"stream": true` 流式 SSE）：
   ```sh
   curl http://127.0.0.1:11435/ai-gateway/v1/chat/completions \
     -H "Content-Type: application/json" \
     -d '{
       "model": "my-qwen",
       "messages": [{"role": "user", "content": "请简述 Tensor Parallelism 的作用"}],
       "stream": false
     }'
   ```

### 8.6 日常运维与故障排查

```sh
csghub-lite cluster dist ls                                # 查看所有分布式部署状态
csghub-lite cluster dist show <DEPLOYMENT_ID>              # 查看拓扑、端口、各节点详情
csghub-lite cluster dist logs <DEPLOYMENT_ID> --tail 100   # 聚合查看 Head + Worker 脱敏日志
csghub-lite cluster dist stop <DEPLOYMENT_ID>              # 优雅停止整组容器
csghub-lite cluster dist start <DEPLOYMENT_ID>             # 重新启动已停止/失败的部署
csghub-lite cluster dist rm <DEPLOYMENT_ID>                # 彻底删除部署并清理容器与缓存
```

- **外置主控重启**：重启主控机 `csghub-lite` 后自动无感接管远端运行中的 Linux 容器，推理不中断。
- **算力节点重启**：开启 `auto_recover`（默认开启）且 EE 授权有效时，节点重启后自动按组重新拉起。
- **License 过期安全保障**：过期后禁止新建/启动/发布，但仍可在主控查看列表、拉取日志、安全停止或删除已有容器。

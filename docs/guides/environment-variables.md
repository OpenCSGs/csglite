# 环境变量参考

本文集中列出 CSGLite 提供的环境变量。除安装器变量外，修改环境变量后需要重启
`csghub-lite` 服务才能生效。

Linux / macOS 示例：

```bash
export CSGHUB_LITE_ROCM_SINGLE_ENGINE=0
csghub-lite serve
```

Windows PowerShell 示例：

```powershell
$env:CSGHUB_LITE_ROCM_SINGLE_ENGINE = "0"
csghub-lite serve
```

布尔变量通常接受 `1`、`true`、`yes`、`on` 和
`0`、`false`、`no`、`off`。安装脚本中明确标注为 `1` 的开关除外。

## 服务和界面

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CSGHUB_LITE_SERVER_URL` | `https://hub.opencsg.com` | CSGHub 服务地址。仅在配置文件未设置 `server_url` 时作为默认值。 |
| `CSGHUB_LITE_AI_GATEWAY_URL` | `https://opencsg.com/aigateway` | AI Gateway 地址。仅在配置文件未设置 `ai_gateway_url` 时作为默认值。 |
| `CSGHUB_LITE_CLOUD_PROVIDER_NAME` | `csghub` | 云端模型 provider 名称。仅在配置文件未设置时生效。 |
| `CSGHUB_LITE_OPENAI_STREAM_DEFAULT` | `false` | OpenAI Chat Completions 请求未传 `stream` 时是否默认使用流式响应。请求参数优先。 |
| `CSGHUB_LITE_HIDDEN_NAV_ITEMS` | 空 | 用逗号分隔要隐藏的 Web UI 导航项。可用节点 ID 与说明见 [配置指南：隐藏左侧导航节点](configuration.md#隐藏左侧导航节点)。只隐藏入口，不禁用 URL。 |
| `CSGHUB_LITE_LOG_STDERR` | `1` | 设置为 `0` 时停止向标准错误输出日志。 |
| `CSGHUB_LITE_DISABLE_FILE_LOGGING` | 空 | 设置为任意非空值时禁用 `~/.csghub-lite/logs/` 文件日志。 |
| `CSGHUB_LITE_REGION` | 自动检测 | 区域提示。常用值为 `CN` 或 `intl`，影响安装下载源、升级源、转换依赖、Python 包镜像，以及未自定义时的 Hugging Face Hub 地址（国内 `https://hf-mirror.com`，国外 `https://huggingface.co`）。 |

## llama.cpp 本地推理

请求中的显式运行参数优先于对应的环境变量。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CSGHUB_LITE_LLAMA_SERVER` | 自动查找 | 指定 `llama-server` 可执行文件的绝对路径。 |
| `CSGHUB_LITE_LLAMA_READY_TIMEOUT` | 按模型大小计算 | 等待 `llama-server` 就绪的超时。支持 Go duration（如 `45m`、`90s`）或秒数。自动值为 2 分钟加每 GiB 约 1 分钟，范围 2–45 分钟；无法读取文件时为 20 分钟。 |
| `CSGHUB_LITE_LLAMA_NUM_CTX` | 模型感知，通常 `8192` 或 `16384` | 默认上下文长度，最小有效值为 `1024`。模型声明至少 16384 时默认最多扩展到 16384。该值对所有模型生效（含 embedding 模型），并会被模型自身的最大上下文长度截断——llama-server 会一次性按上下文长度预分配 KV cache，超出模型上限只会白白占用内存。 |
| `CSGHUB_LITE_LLAMA_USE_MODEL_MAX_CTX` | `false` | 未显式设置 `num_ctx` 时，使用模型元数据声明的最大上下文。可能显著增加内存占用。 |
| `CSGHUB_LITE_LLAMA_NUM_PARALLEL` | `1` | 单个 `llama-server` 的并行槽位数，不是同时加载的模型数量。实际 `--ctx-size` 为每槽上下文乘以该值。 |
| `CSGHUB_LITE_LLAMA_EMBEDDING_POOLING` | 按模型族选择 | 强制 embedding pooling，例如 `last`、`cls` 或 `mean`。Qwen3 Embedding 默认 `last`。 |
| `CSGHUB_LITE_ROCM_SINGLE_ENGINE` | ROCm 主机为开启 | ROCm 主机默认只保留一个 llama 文本/Embedding 引擎。设置为 `0` 可允许多个模型同时加载，但会增加显存压力和 ROCm 崩溃风险。 |
| `CSGHUB_LITE_ROCM_UNIFIED_MEMORY` | AMD APU 自动开启 | 控制 `GGML_CUDA_ENABLE_UNIFIED_MEMORY`。仅 APU 默认开启；ROCm 独显默认关闭。 |
| `CSGHUB_LITE_CONVERTER_URL` | 内置转换器 | 覆盖 `convert_hf_to_gguf.py` 下载地址。通常只用于镜像测试或版本调试。 |

设置页面的“按模型最大上下文”持久化为
`config.json` 中的 `inference.llama_use_model_max_ctx`。该默认值同时作用于
Web UI 和未显式传入 `num_ctx` 的外部 API 请求；环境变量
`CSGHUB_LITE_LLAMA_USE_MODEL_MAX_CTX` 显式设置时优先。此前配置中没有本地推理
默认值分组，因此该选项使用独立的 `inference` 配置段，而不复用浏览器状态。

未显式设置 GPU 层数时，CSGLite 不向当前 `llama-server` 传递 `-ngl`，
由 llama.cpp 根据空闲设备内存自动 fit。GPU 层数目前通过 API/CLI 运行参数设置，
没有对应环境变量。

## Python 模型运行时和包镜像

这些变量影响 Diffusers、ASR、Python Embedding 及模型转换环境中的依赖安装。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CSGHUB_LITE_PACKAGE_MIRROR` | 国内为 `tsinghua`，其他地区为 `official` | 普通 Python 包镜像策略。`tsinghua`/`tuna` 使用清华 PyPI；`official`/`global` 使用官方源；`aliyun` 可显式用于普通包。PyTorch 默认始终使用阿里云 PyPI 和对应硬件 wheel。MLX 图像 overlay 和 Qwen3-TTS 的 MLX overlay 默认使用清华 PyPI。显式 `CSGHUB_LITE_TORCH_INDEX_URL` 或 `CSGHUB_LITE_PYPI_INDEX_URL` 会覆盖对应安装。 |
| `CSGHUB_LITE_TORCH_INDEX_URL` | 阿里云对应硬件 wheel | 完整覆盖 PyTorch pip index URL，同时停用自动配置的 find-links。未设置时 CUDA、ROCm 和 CPU 使用阿里云 wheel。 |
| `CSGHUB_LITE_PYPI_INDEX_URL` | 按镜像选择 | 完整覆盖普通 Python 包的 pip index URL。 |
| `CSGHUB_LITE_AI_RUNTIME_DEVICE` | `auto` | 设为 `cpu` 时强制 Diffusers、ASR、TTS 运行时使用 CPU：跳过 GPU 检测、按 CPU 安装 PyTorch，并让 image worker 忽略可用的 GPU。用于 GPU 主机上设备对检测可见但 PyTorch 用不了（驱动缺失、权限、`CUDA_VISIBLE_DEVICES` 为空）时退回 CPU。macOS 忽略该变量。 |

ASR worker 还支持以下高级调优变量：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CSGHUB_ASR_CHUNK_SECONDS` | `30` | FunASR 长音频分块秒数。 |
| `CSGHUB_ASR_LONG_AUDIO_THRESHOLD_SECONDS` | 与分块秒数相同 | 超过该时长后启用长音频分块。 |
| `CSGHUB_TTS_QWEN3_RUNTIME` | `auto` | Qwen3-TTS 用哪个运行时：`auto`（Apple Silicon 上装好了 mlx-audio 就用 MLX，否则 PyTorch）、`mlx`、`torch`。同一份权重在 M 系列芯片上 MLX 首包 0.12s、RTF 0.5，PyTorch-MPS 首包 1.65s、RTF 2.6。auto 下 MLX 起不来会回退 PyTorch。 |
| `CSGHUB_IMAGE_QWEN21_RUNTIME` | `auto` | Qwen-Image-2.1 图像后端选择：`auto` 会让 MLX 格式的 Qwen-Image-2.1 模型（如 `mlx-community/Qwen-Image-2.1-MLX-4bit`、`OsaurusAI/Qwen-Image-2.1-Turbo-mflux-4bit`）在 Apple Silicon 上使用 MFLUX/MLX；`mlx` 只接受 MLX 格式模型；`diffusers` 只接受标准 Diffusers 权重。MLX 模型不支持在 Linux/Windows 上回退到 Diffusers。MFLUX 需要 Python 3.10+，并且当前仅支持文生图和单图 img2img。 |
| `CSGHUB_TTS_STREAM_FIRST_CHUNK_CHARS` | `6` | 流式合成时开头一段的字数上限。首包延迟基本与这个字数成正比（实测 Apple MPS 上 Qwen3-TTS 约 0.25s/字），机器慢就调小，机器快可调大以保留更完整的语调。 |
| `CSGHUB_ASR_USE_VAD` | `false` | 是否为 FunASR 启用 VAD。 |
| `CSGHUB_ASR_VAD_MODEL` | `fsmn-vad` | VAD 模型名称。 |
| `CSGHUB_ASR_VAD_MAX_SEGMENT_MS` | `30000` | VAD 单段最大毫秒数。 |
| `CSGHUB_ASR_LIVE_PARTIALS` | `true` | 是否在实时会话中生成中间结果。模型跟不上音频时可关掉，只保留每轮的最终结果。 |
| `CSGHUB_ASR_LIVE_PARTIAL_WINDOW_SECONDS` | `15` | 单次中间结果回看的音频秒数。中间结果靠重新转写实现，覆盖整轮音频会让每一次都比上一次更贵。 |
| `CSGHUB_ASR_LIVE_MAX_BUFFER_SECONDS` | `60` | 单轮音频缓冲上限。一直不提交的调用方不会让缓冲无限增长，超出部分丢弃最旧的音频。 |
| `CSGHUB_ASR_WARMUP` | `true` | 是否在报告 ready 之前跑一次空转推理。首次推理比之后每一次都慢好几秒，预热把这段成本挪到加载阶段。 |
| `FUNASR_TRUST_REMOTE_CODE` | `false` | 是否允许 FunASR 模型执行远程自定义代码。仅对可信模型开启。 |

TTS worker 支持：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CSGHUB_TTS_WARMUP` | `true` | 是否在报告 ready 之前合成一小段丢弃的语音，理由同上。 |

## 主安装脚本

这些变量用于 `install.sh` 或 `install.ps1`，只影响安装过程。部分底层安装选项
当前仅由 Linux/macOS shell 安装器使用。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CSGHUB_LITE_VERSION` | 最新版本 | 安装指定 CSGLite release，例如 `v0.9.35`。 |
| `CSGHUB_LITE_FORCE` | 空 | 设置为 `1` 时跳过已有安装确认并强制继续。 |
| `CSGHUB_LITE_LLAMA_CPP_TAG` | 与内置转换器锁定的 tag | 指定安装的 llama.cpp release tag。随版本更新，不建议单独覆盖。 |
| `CSGHUB_LITE_LLAMA_ROCM_VERSION` | 自动检测 | 指定 Linux ROCm 包版本（`主版本.次版本`），用于自动检测失败时。 |
| `CSGHUB_LITE_AUTO_INSTALL_LLAMA_SERVER` | `1` | 设置为非 `1` 时不自动安装 `llama-server`。 |
| `CSGHUB_LITE_LLAMA_CPP_INSTALL_CMD` | 空 | 自定义 llama.cpp 安装命令。命令执行后仍需能找到 `llama-server`。 |
| `CSGHUB_LITE_LLAMA_SERVER_INSTALL_DIR` | 与 CSGLite 可执行文件同目录或系统 bin | 指定 llama.cpp 二进制和库的安装目录；当前用于 shell 安装器。 |
| `CSGHUB_LITE_AUTO_INSTALL_CUDA_LIBS` | `1` | Linux NVIDIA 安装时是否自动补齐缺失的 CUDA 用户态运行库；当前用于 shell 安装器。 |
| `CSGHUB_LITE_AUTO_INSTALL_PATCHELF` | `1` | Linux 上缺少 `patchelf` 时是否尝试自动安装；当前用于 shell 安装器。 |

安装时也会读取 `CSGHUB_LITE_REGION` 来选择 GitHub 或内部镜像优先级。

## AI Apps

以下变量主要用于镜像测试、私有镜像或自定义安装位置。普通用户无需设置。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CSGHUB_LITE_DOCKER_PATH` | 自动查找 | 指定 Docker CLI 路径，供小智等 Docker 应用使用。 |
| `CSGHUB_LITE_CLAUDE_DIST_BASE_URL` | 内置版本化镜像 | Claude Code 发布包基础 URL。 |
| `CSGHUB_LITE_OPEN_CODE_DIST_BASE_URL` | 内置版本化镜像 | OpenCode 发布包基础 URL。 |
| `CSGHUB_LITE_OPEN_CODE_REVIEW_DIST_BASE_URL` | 内置版本化镜像 | Open Code Review 发布包基础 URL。 |
| `CSGHUB_LITE_CODEX_DIST_BASE_URL` | 内置版本化镜像 | Codex CLI 发布包基础 URL。 |
| `CSGHUB_LITE_CODEX_APP_DIST_BASE_URL` | 内置版本化镜像 | Codex App 发布包基础 URL。 |
| `CSGHUB_LITE_CSGCLAW_LATEST_URL` | CSGClaw 官方 latest 地址 | 覆盖 CSGClaw 最新版本元数据地址。 |
| `CSGHUB_LITE_CSGSTUDIO_MANIFEST_URL` | CSGLab release `downloads.json` | 覆盖 CSGLab 的 downloads manifest，同时决定平台是否可用。 |
| `CSGHUB_LITE_CSGSTUDIO_APPLICATIONS_DIR` | `/Applications`（不可写时为 `~/Applications`） | macOS 上 CSGLab.app 的安装目录。 |
| `CSGHUB_LITE_ZCODE_SITE_URL` | ZCode changelog | ZCode 版本发现页面。 |
| `CSGHUB_LITE_ZCODE_DIST_BASE_URL` | ZCode 国内 CDN | ZCode 安装包基础 URL。 |
| `CSGHUB_LITE_PI_PACKAGE` | `@mariozechner/pi-coding-agent@latest` | Pi 的 npm 包规格。 |
| `CSGHUB_LITE_PI_INSTALL_ROOT` | `~/.local/share/pi-coding-agent` | Pi 用户级安装目录。 |
| `CSGHUB_LITE_TMPDIR` | `~/.csghub-lite/tmp/...` | 直接运行部分内置应用安装脚本时覆盖临时目录。由 CSGLite 启动脚本时会自动设置到存储根下。 |

## 原生 SGLang 推理

native SGLang 只在 Linux + CUDA/ROCm 上可用；macOS/Windows 继续使用 llama.cpp。
显式选择 SGLang 或安装/配置了 SGLang 但探测失败时会明确报错，不会静默转换为 GGUF。

| 变量 | 说明 | 默认值 |
|---|---|---|
| `CSGHUB_LITE_SGLANG_PYTHON` | 指定带 SGLang 的 Python 解释器；优先级最高 | 自动探测 `/opt/sglang/bin/python`、Lite 运行时目录、`PATH` |
| `CSGHUB_LITE_SGLANG_DISABLE` | `1` 时禁用 native SGLang（legacy 固定模型容器会自动设置） | 未设置 |
| `CSGHUB_LITE_SGLANG_REQUIRE` | `1` 时即使未找到解释器也视为“已配置 SGLang”；探测失败必须报错而不是回退转换 | 未设置 |
| `CSGHUB_LITE_SGLANG_ROCM_ARCH` | 指定 SGLang ROCm 算子的编译目标，设置后校验所有可见 GPU 的架构 | ROCm 镜像自动设置为编译目标 |
| `CSGHUB_LITE_SGLANG_READY_TIMEOUT` | 等待 `/health` 的启动超时，支持 `45m` 或秒数 | `30m` |
| `CSGHUB_LITE_SGLANG_TP_SIZE` / `SGLANG_TP_SIZE` | 显式张量并行卡数；默认单卡。超过可见 GPU 数会报错 | `1` |
| `CSGHUB_LITE_SGLANG_BASE_GPU_ID` / `SGLANG_BASE_GPU_ID` | 起始 GPU 偏移，参与显存估算 | `0` |
| `CSGHUB_LITE_SGLANG_MEM_FRACTION` / `SGLANG_MEM_FRACTION` | 覆盖估算的 `--mem-fraction-static`（0.05–0.90） | 按权重、KV、可见显存估算 |
| `CSGHUB_LITE_SGLANG_EXTRA_ARGS` / `SGLANG_EXTRA_ARGS` | 高级 SGLang 参数 JSON 数组，支持 `["--flag","value"]` 与 `["--flag=value"]`。模型/主机/端口/服务名/API key 等身份参数不能覆盖；重复管理参数会被拒绝 | 未设置 |
| `MAX_JOBS` | 覆盖 SGLang/JIT 编译并发；未设置时按容器 cgroup CPU 与内存保守计算（4 CPU/8GiB 为 2） | 自动 |

模型设置中的 `num_ctx`、`num_parallel`、`dtype` 与后端选择保存在
`config.json` 的 `inference.models` 下。请求值优先于每模型设置；显式
`f16`/`bf16`/`f32` 会传给 SGLang，GGUF 量化名会被拒绝。工具调用解析器根据模型
家族、版本和 tokenizer chat template 选择；未知/未验证模型不会宣称支持函数调用。

## 企业版 License

| 变量 | 说明 | 默认值 |
|---|---|---|
| `CSGHUB_LITE_LICENSE_FILE` | License 文件路径 | `<存储根目录>/license.key` |
| `CSGHUB_LITE_LICENSE` | 直接提供 `LICENSE KEY` PEM 文本，优先于文件；设置后不能通过 API 或 CLI 安装、删除 License | 未设置 |
| `CSGHUB_LITE_LICENSE_PUBLIC_KEY_FILE` | 用指定 PEM 公钥替代内置的 CSGHub 签发方公钥，仅用于预发环境联调 | 未设置，使用内置公钥 |

详见 [`license` 命令](../cli/license.md) 与
[企业版 License 功能门控设计](ee-license-design.md)。

## 局域网算力集群

| 变量 | 说明 | 默认值 |
|---|---|---|
| `CSGHUB_LITE_CLUSTER_SECRET` | 共享密钥（至少 4 位，建议 12 位以上）。用同一密钥安装的机器自动组成一个集群，不需要任何 create / join 操作；覆盖 `config.json` 中的 `cluster.secret`。安装脚本会把它写入配置文件 | 未设置 |
| `CSGHUB_LITE_CLUSTER_NAME` | 自动组网时集群的显示名 | `CSGLite Cluster` |
| `CSGHUB_LITE_CLUSTER_JOIN_TOKEN` | 本机未入集群时，启动后用该令牌自动加入（不用共享密钥时的另一种批量部署方式） | 未设置 |
| `CSGHUB_LITE_CLUSTER_ADDR` | 节点间 mTLS 监听地址；各节点端口可以不同，发现记录里带真实端口 | `:11438` |
| `CSGHUB_LITE_CLUSTER_SEEDS` | 逗号分隔的成员地址（`host` 或 `host:port`），多播不可用时用来找到集群 | 未设置 |
| `CSGHUB_LITE_CLUSTER_DISCOVERY` | `mdns` 用多播 DNS 自动发现；`none` 只用静态地址与成员表 | `mdns` |
| `CSGHUB_LITE_CLUSTER_ADVERTISE_HOST` | 多网卡机器上对外公布的主机名或 IP | 未设置，自动取对方连过来的地址 |
| `CSGHUB_LITE_CLUSTER_DISABLED` | `1` 时不启动集群组件，`/api/cluster*` 返回 503 | 未设置 |
| `CSGHUB_LITE_DOCKER_MODEL_DIRS` | 分布式容器部署（EE）`local_path` 模式下允许只读挂载的额外宿主机目录白名单（按系统路径分隔符分隔，如 Linux `:`；不可通过 API 远程修改） | 仅允许节点 `model_dir` |

详见 [`cluster` 命令](../cli/cluster.md)、
[局域网算力集群设计](lan-cluster-design.md) 与
[通用 Docker 容器化推理与多机分布式集群设计（EE）](distributed-container-cluster-design.md)。

## 开发和内部保留变量

| 变量 | 用途 |
| --- | --- |
| `CSGHUB_LITE_API_TARGET` | Web/Vite 开发服务器代理目标；默认 `http://localhost:11435`。不影响发布版 Web UI。 |
| `CSGHUB_LITE_RESTART_PARENT` | 升级重启流程内部使用。不要手动设置。 |
| `CSGHUB_LITE_USER_SHELL` | AI App shell 启动器内部使用。不要手动设置。 |

`PATH`、`HOME`、`TMPDIR`、代理变量、系统 locale，以及 `GITHUB_TOKEN` /
`GITLAB_TOKEN` 等通用外部工具变量不属于 CSGLite 专用环境变量，因此不在本表中。

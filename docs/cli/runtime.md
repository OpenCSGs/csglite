# csghub-lite runtime

查看或升级本地 Python 运行时：image（Diffusers）、ASR（语音识别）、TTS（语音合成）。

## 用法

```bash
csghub-lite runtime status [image|asr|tts]
csghub-lite runtime upgrade [image|asr|tts] [--pipeline 类名]
```

## 说明

三类模型分别运行在各自的 Python 虚拟环境中，位于 csghub-lite 存储根目录下（默认 `~/.csghub-lite`）：

- `status` 不带参数时显示全部三个运行时的就绪状态；image 运行时还会显示已安装和最新可用的 diffusers 版本，检测到 GPU 时还会显示 venv 内 PyTorch 的实际构建（`torch:` 一行）
- image 运行时会在检测到 GPU 时探测 PyTorch 能否真正使用它：如果安装的是 CPU-only wheel，`status` 会显示 not ready 并说明原因，`runtime upgrade` 会自动从对应的 CUDA/ROCm 索引重装 PyTorch
- 如果 PyTorch 本身是 CUDA/ROCm 构建但看不到设备，`status` 会提示检查驱动、设备权限和 `CUDA_VISIBLE_DEVICES`（ROCm 为 `HIP_VISIBLE_DEVICES`），这种情况不会重复下载 PyTorch；如果确认要用 CPU，设置 `CSGHUB_LITE_AI_RUNTIME_DEVICE=cpu` 后重启服务，运行时会跳过 GPU 检测并按 CPU 安装
- GPU 容器里如果只有 `/dev/nvidia*` 和驱动库、没有 `nvidia-smi`，也会被识别为 CUDA；只有 `/proc/driver/nvidia/version` 不算，因为它是宿主内核视图，CPU 容器里也存在
- ROCm 需要同时看到 ROCm userspace 和 `/dev/kfd`，两者缺一按 CPU 处理
- ASR/TTS worker 在 PyTorch 看不到 GPU 时会回退到 CPU，并在日志里说明
- `upgrade` 不带参数时升级 image（Diffusers）运行时；运行时缺失时也会执行完整安装
- `image` 可用别名 `diffusers`；升级 ASR 或 TTS 运行时会同时以最新版本重装 PyTorch，下载量可能较大
- `--pipeline` 只适用于 image 运行时：升级后验证已安装的 diffusers 是否提供该 Pipeline 类（必须是 DiffusionPipeline 子类，例如 `QwenImage21Pipeline`），缺失时命令以非零退出并提示

新模型可能需要更新版本的 diffusers（例如 Qwen-Image-2.1 需要 diffusers 0.41.0 及以上，旧版本会报 `module diffusers has no attribute QwenImage21Pipeline`）。这类新版本的 diffusers 依赖较新的 huggingface_hub，与 transformers 4.x 不兼容，因此升级会把 transformers 一并升到 5.x；全新安装（首次安装或后台服务自动安装）解析依赖时会采用索引提供的最新版本（通常是 transformers 5.x）。升级是否解决报错取决于配置的包索引实际提供的版本：如果镜像尚未同步最新版本，升级后版本不变，此时可检查 `CSGHUB_LITE_PACKAGE_MIRROR` 或 `CSGHUB_LITE_PYPI_INDEX_URL` 指向的索引，或改用官方索引。建议加 `--pipeline 类名`，让命令直接验证升级结果。

如果后台服务正在运行且已加载模型（图像、ASR、TTS），请先卸载模型（例如 `csghub-lite stop model MODEL`）再升级；正在运行的 worker 会继续使用启动时的包版本。升级过程被中断（例如 Ctrl-C）时可能留下不完整的虚拟环境，重新执行一次 `runtime upgrade` 即可修复。

## 示例

```bash
# 查看全部运行时状态
csghub-lite runtime status

# 查看 image (Diffusers) 运行时状态
csghub-lite runtime status image

# 升级 image (Diffusers) 运行时（默认）
csghub-lite runtime upgrade

# 升级并验证 Qwen-Image-2.1 所需的 Pipeline 类
csghub-lite runtime upgrade --pipeline QwenImage21Pipeline

# 升级 ASR 运行时
csghub-lite runtime upgrade asr
```

## Linux NVIDIA 上的 Maya

标准安装脚本在有 NVIDIA GPU 的 Linux x86_64 上同时安装 llama.cpp 和 Maya。Maya 的首个包使用 CUDA 12.9，要求 AVX2、NVIDIA 575 系列或更高驱动，以及 compute capability 8.0、8.6 或 12.0。Colab G4 的 RTX PRO 6000 Blackwell 使用独立的 sm120 原生包。安装时从公开 OSS 下载与可见 GPU 匹配的运行包，校验 SHA256 并检查动态库，成功后才切换当前版本。跳过 Maya 可设置 `CSGHUB_LITE_INSTALL_MAYA=0`。

```bash
csghub-lite runtime install-maya
csghub-lite runtime status maya
```

在已发布的 Lite v1.0.7 上使用 Colab G4 时，可在运行标准安装脚本或 `runtime install-maya` 之前指定 G4 镜像目录：

```bash
export CSGHUB_LITE_MAYA_MIRROR=https://opencsg-public-resource.oss-cn-beijing.aliyuncs.com/maya-releases/sm120
```

下载首个支持的模型时可以限定仓库版本和量化：

```bash
csghub-lite download start peasantsmith/GLM-5.3-Flash-Maya-GGUF \
  --source huggingface --revision 6f6c6a8394c32f556c09bea0a06dce0b76a3dc37 --quant IQ2_XXS
# 下载完成后，使用带仓库来源的本地 ID 查看实际后端
csghub-lite model-config huggingface/peasantsmith/GLM-5.3-Flash-Maya-GGUF
```

v1.1.84 的 Linux amd64 运行包大小如下。解压大小按普通文件合计，模型权重另计。

| GPU | 下载 | 解压 |
| --- | ---: | ---: |
| Ampere（sm80/sm86） | 151.07 MiB | 390.15 MiB |
| Colab G4 / Blackwell（sm120） | 108.06 MiB | 298.59 MiB |

支持的权重为 GLM-5.3-Flash 的 Maya-S v2 IQ2_XXS 三片 GGUF，合计约 96.47 GB。先下载或导入完整分片。若同一个模型目录含有多种量化，可用 `model-config MODEL --dtype IQ2_XXS` 选择。首次加载时 Lite 校验各分片并在存储根目录的 `cache/maya` 生成 pack 和 tokenizer，同一版本和同一组权重可复用。日常运行沿用 `csghub-lite run MODEL`。

在自动模式下，GPU、分片和参数均兼容时选择 Maya，其他 GGUF 或 embedding 走 llama.cpp。可通过 `csghub-lite model-config MODEL` 查看 `effective_backend`，也可以用 `--backend maya` 检查指定模型无法使用 Maya 的原因，或用 `--backend llama` 固定使用 llama.cpp。Maya 的进程日志随 Lite 的文件日志开关写入 `logs/maya-server.log`。

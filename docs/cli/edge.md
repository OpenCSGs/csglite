# 贡献算力

`edge` 使用本机服务配置的 CSGHub 账号，管理通过端侧连接向网关提供的模型。各子命令输出 JSON。先启动本机服务并查看连接状态。

```sh
csghub-lite start
csghub-lite edge status
csghub-lite edge enable
```

在 `status` 输出中查看 `signed_in`、`state`、`model_limit`，从 `models` 中选择就绪模型的 `id`。下例中的 `MODEL_ID` 替换为这个完整 ID。`--name` 是对外展示的模型名，申请会提交给 CSGHub 审核。价格单位为每百万 token 的人民币分，例如 `100` 表示 1 元。

```sh
csghub-lite edge apply MODEL_ID --name lab-model --prompt-price 100 --completion-price 200 --max-concurrency 4
csghub-lite edge applications --page 1 --per 20
csghub-lite edge earnings --month 2026-01
csghub-lite edge balance
csghub-lite edge statements
```

就绪模型的 `inference_protocols` 列出共享后的推理接口。文生图、图片编辑、音频转写、语音合成和实时转写使用 `--media-price` 按结果计价，单位为分，默认免费。例如，按每张图片 0.10 元共享图片模型：

```sh
csghub-lite edge apply MODEL_ID --name Qwen-Image --prompt-price 0 --completion-price 0 --media-price 10 --max-concurrency 4
```

实时语音对话使用获批的本地聊天模型，以及节点配置的默认本地 ASR 和 TTS 模型。实时会话同时受 CSGHub 内容审核策略约束。网关在转发 `/v1/realtime` 或 `/v1/realtime/transcription` 的 WebSocket 握手时，须将查询参数 `model` 替换为获批申请中保存的完整本地模型 ID。

`edge apply` 也支持 `--token`、`--server-url` 和 `--ai-gateway-url`，可在提交申请时设置本机使用的账号与平台地址。从局域网 endpoint 一步创建并共享模型，或按网关服务名提交申请，见[网关模型服务](gateway.md)。

`earnings` 默认查询当月。用 `edge withdraw APPLICATION_ID` 撤回指定申请，ID 来自申请列表。用 `edge disable` 关闭本机的端侧连接。公网集群 Worker 向自己的 Master 共享模型使用 `cluster share`，详见[集群命令](cluster.md)。

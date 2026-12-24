# Go 架构说明

- `cmd/server` 负责启动 HTTP 服务、信号处理和运行时配置。
- `internal/modelapi` 提供 `/v1/*` OpenAI 兼容接口、对话、生图、文件和上游调用。
- `internal/admin` 提供管理面板、账号、用户密钥、日志、设置、图片存储和后台任务。
- `internal/chatgpt` 负责 ChatGPT 上游协议、SSE、文件上传和图片结果解析。
- `internal/admin/web_dist` 是 Vue 管理面板的嵌入式构建资源。
- `data/` 是运行时持久化边界，代码和容器更新不删除该目录。

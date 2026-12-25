# ChatGPTAPI Go

当前发布版本为 **v3.3.60**，本次更新统一图片和对话文件上传大小限制，降低大文件解析带来的内存峰值。

ChatGPTAPI 的 Go 重构版本，提供 OpenAI 兼容接口和管理面板。账号管理、对话、生图、日志、设置、用户密钥和图片存储等主要功能保持原项目行为。

## 快速部署

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo bash
```

首次安装会生成管理员密钥，并保存到安装目录 `.env`。管理员密钥不要求 `sk-` 前缀。数据保存在安装目录的 `data/`，更新镜像或重新创建容器不会删除该目录。安装脚本会将 `data/` 所有者设置为容器用户 `chatgptapi`（UID `100`、GID `101`），确保 SQLite 可以正常创建和写入数据库。

安装脚本默认进入交互式配置，会依次询问部署目录、Web/API 端口、线程池容量和管理员密钥。管理员密钥留空会自动生成随机密钥；面板一键更新默认启用，脚本会自动检测已有 Go 数据目录、旧 `docker run` 容器和 Docker socket GID 并完成配置。旧 `docker run` 容器切换到 Compose 前会先询问，`data/` 不会被删除。

非交互安装：

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo NON_INTERACTIVE=1 INSTALL_DIR=/opt/chatgpt2api bash
```

自动化安装并允许删除同名旧容器：

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo bash -s -- --yes
```

常用参数：`--install-dir`、`--port`、`--thread-tokens`、`--auth-key`、`--image`、`--branch`、`--disable-update`。使用 `--help` 查看完整说明。

## 3.3.60 更新说明

- 参考图最多支持 10 张，单张图片限制为 10MB，图片合计限制为 100MB。
- 对话文件附件单文件限制为 10MB，前端和后端都会在读取和解析前拒绝超限文件。
- Base64、data URL、multipart 和远程图片输入在解码或完整读取前执行大小检查，超限时提示压缩后重试。

## 3.3.59 更新说明

- 对话上下文压缩只提取历史文本，忽略历史图片和文件，避免压缩前发生整图解码或重复上传。
- 增加图片编辑像素内存上限，并在图片响应 Base64 解码后释放原始字符串引用。
- 账号生命周期巡检、清理预览和模型发现改为逐条读取，减少管理操作的峰值内存占用。
- 补齐图片失败诊断字段和上游拒绝访问的重试分类，修复流式响应重复文本处理。

## 3.3.58 更新说明

- 修复版本检查后“立即更新”按钮闪现后消失的问题。
- 页面没有当前浏览器发起的更新任务时，不再恢复历史更新任务轮询，避免旧任务状态覆盖当前检查结果。

## 面板一键更新

发现新版本后，管理员可以在版本弹窗点击“立即更新”。服务会启动一个独立的一次性更新容器，由它执行 `docker compose pull && docker compose up -d`。更新容器不属于 Compose 主服务，因此主容器重建期间更新流程不会中断。任务创建后立即显示进度记录，关闭侧栏只隐藏界面，后台任务继续运行；容器重启导致连接短暂中断时，前端会通过 `/version` 确认运行中的实际版本，确认目标版本后自动结束进度并刷新页面。更新任务超过 15 分钟仍未确认完成时会停止等待并提示检查容器日志。重建失败时会尝试恢复更新前的镜像，并在任务记录中显示回滚结果。

该功能需要主容器挂载 `/var/run/docker.sock` 和部署目录。`deploy/install.sh` 会自动检测 Docker socket GID，并把实际部署目录写入 `.env`，默认目录为 `/opt/chatgpt2api`。如果使用自定义目录，请以实际目录执行安装脚本，例如：

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo INSTALL_DIR=/opt/chatgpt2api bash
```

旧版 `v3.3.45` 的 Compose 配置没有 Docker socket 和部署目录挂载，升级到 `v3.3.46` 时需要先执行一次上述安装脚本完成引导，脚本会保留已有 `.env` 和 `data/`。之后的新版本可以直接在面板点击“立即更新”。

挂载 Docker socket 会赋予容器较高的宿主机权限，请妥善保护管理员密钥。设置 `CHATGPT2API_UPDATE_ENABLED=false` 可以关闭面板一键更新接口。

## 用户密钥违规限流

系统设置中的违规次数和冷却时间会作用于对话、Responses、Messages 和生图请求。达到设置的违规次数后，接口保留上游官方违规文本，并追加累计次数和限制时长提示；冷却期间的请求会在鉴权阶段直接返回提示，不会占用并发、额度、图片任务槽位或上游账号。冷却结束后会自动开启新的违规统计周期。

## Docker 更新

```bash
cd /opt/chatgpt2api
docker compose pull
docker compose up -d
```

发布版本使用 `v*` Git tag 构建镜像。现有数据目录和 `.env` 不属于镜像内容，升级时会继续复用。

从 Python 版本切换时，请先在旧面板导出需要保留的数据。Go 与 Python 的数据库结构不同，旧数据库不会自动导入，详见 `docs/deployment.md`。

## 批量账号导入与额度同步

账号管理支持普通 JSON、完整备份、Session、CPA 和 Sub2API 批量导入。前端会按每批最多 100 个账号、单批请求体不超过 4 MiB 自动分批提交；服务端管理 JSON 请求体上限为 32 MiB，超限时返回 HTTP 413 并提示分批处理。

导入记录支持根字段或 `credentials`、`credential`、`tokens`、`auth` 子对象中的 Access Token、Refresh Token 和 ID Token。导入时可指定目标分组，`__ungrouped__` 表示未分组。重复导入会更新本次提供的字段，并保留已有的额度、状态和运行诊断。

账号同步和额度刷新在发送上游请求前执行。同步结果兼容 `image_gen`、`image_generation`、`image`、`images` 等额度字段，以及数字或字符串形式的剩余额度和多种重置时间字段。

## 上游请求与账号切换

文本对话按 `image_max_account_attempts` 在账号之间切换，不受图片重试开关 `image_account_retry_enabled` 影响；图片请求才同时受这两个配置控制。客户端主动取消请求时会停止重试并记录为客户端取消，不会把账号误判为上游失败。

如果日志显示 `ChatGPT 首页预热失败：HTTP 403` 且 `egress_mode=direct`，说明当前直连出口被 Cloudflare 拒绝。请为账号或账号分组配置可用代理后重试；这通常不是账号额度问题。

## 调用日志的失败口径

调用日志按 Python 项目的 `call_outcome` 规则归类，避免把官方限制和策略文本误计为账号或上游失败：

| `outcome` | 触发条件 | 日志展示 | 是否失败 |
| --- | --- | --- | --- |
| `success` | 正常完成 | 成功 | 否 |
| `partial_success` | 生图只成功部分数量 | 部分成功 | 否 |
| `text_review` | HTTP 400；内容策略、审核拒绝、输入无效、上游返回文本或不支持模型 | 文本 | 否 |
| `rate_limited` | HTTP 429；图片额度耗尽、账号限流、文件上传限流 | 限流 | 否 |
| `failed` | 认证失败、网络断开、超时、上游 5xx、下载或存储失败等真正错误 | 失败 | 是 |
| `client_canceled` | 客户端或代理主动取消请求（日志状态码 499） | 客户端取消 | 否 |

对话返回普通的助手文本或违规说明时按正常文本响应记录；生图返回策略说明时记录为 `text_review`，图片额度耗尽时记录为 `rate_limited`。

## 日志详情步骤耗时

图片调用详情会按图片序号和账号尝试分别记录步骤耗时、阶段事件和状态，多张生图和账号切换均可展开核对。所有步骤明细默认折叠，可手动展开；步骤明细会标明失败、异常后恢复、已跳过和未采集状态。执行列和详情中的用户密钥使用名称或脱敏前缀展示，兼容旧日志中仅记录 Key ID 的情况。

## 运行环境监测

概览页的运行环境卡片由服务端实时采样。Docker/Linux 会优先读取 cgroup 的内存与 CPU 限额，并显示发行版、内核、架构、系统内存、进程内存、进程 CPU、数据盘占用和网卡速率；Windows 使用系统 API 读取工作集内存、进程 CPU 和活动网卡流量。进程 CPU 与网络速率需要一个采样差值，服务首次采集时对应字段显示为空基线。

## 用户密钥模型目录权限

持有有效管理员密钥或用户密钥的请求可以读取 `/api/model-catalog`，用于用户工作台加载可用对话模型和生图模型。模型管理、系统设置、账号管理等管理员接口仍然只允许管理员密钥访问；已认证普通用户访问管理员接口返回 HTTP 403，未认证请求返回 HTTP 401。

## 用户密钥额度与调用限制

用户密钥管理列表的并发列显示当前服务实例的“占用 / 上限”，例如 `0 / 4`；达到上限显示“已满”，未限制时显示“不限”。占用值在列表加载或刷新时读取现有运行时计数，不新增持久化或后台采样。

用户密钥可分别设置对话额度、画图额度和并发上限。请求发往上游前会原子预留所需额度，因此并发请求不会因为同时通过余额检查而超出剩余额度；生图请求会按最终生图数量预留额度。

并发上限只计算正在执行上游调用的请求。异步生图排队时不占用 User Key 并发名额，worker 即将调用上游时才申请名额，并在任务完成、失败或报错后释放。

每个 User Key 的速率限制按并发上限独立计算。并发上限为 `N` 时，令牌桶容量为 `N`，每秒补充 `N` 个令牌，允许突发 `N` 次请求；设为 `0` 时不限制并发和速率。触发并发、额度或速率限制时，请求会在调用上游前被拒绝。

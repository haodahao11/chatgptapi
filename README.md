<p align="center">
  <img src="web-vue/public/logo.svg" width="112" alt="ChatGPT2API logo" />
</p>

<h1 align="center">ChatGPT2API</h1>

<p align="center">将 ChatGPT 官网能力接入 OpenAI 兼容 API，并提供面向多账号、图片任务与自托管场景的管理控制台。</p>

<p align="center">
  <strong>简体中文</strong> · <a href="./README_EN.md">English</a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/version-v3.3.43-111827" alt="Version v3.3.43" />
  <img src="https://img.shields.io/badge/Python-3.13-3776AB?logo=python&logoColor=white" alt="Python 3.13" />
  <img src="https://img.shields.io/badge/Vue-3-4FC08D?logo=vue.js&logoColor=white" alt="Vue 3" />
  <img src="https://img.shields.io/badge/PostgreSQL-18-4169E1?logo=postgresql&logoColor=white" alt="PostgreSQL 18" />
  <img src="https://img.shields.io/badge/Docker-ready-2496ED?logo=docker&logoColor=white" alt="Docker ready" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-AGPL--3.0-blue" alt="License AGPL-3.0" /></a>
</p>

<p align="center">
  <a href="https://github.com/haodahao11/chatgptapi/releases/tag/v3.3.43">v3.3.43 Release</a>
  · <a href="./CHANGELOG.md">更新说明</a>
  · <a href="./docs/README.md">维护文档</a>
</p>

> [!IMPORTANT]
> `v3.3.11` 是新的发布起点。远程 `main` 历史已重新整理，旧版本源代码、Git 标签、Release 和容器镜像不再作为当前发布线维护。3.0 使用全新的 Application Database，不能直接读取 2.x 的分散存储数据；升级时请重新配置或导入账号。

> [!WARNING]
> 本项目通过逆向研究接入 ChatGPT 官网的文本、图片和文件生成能力，并非 OpenAI 官方服务。接口可能随上游变化失效，并可能导致账号受限、临时或永久封禁；请勿使用重要、常用或高价值账号。
>
> 使用者须自行了解技术、账号与合规风险，遵守 OpenAI 服务条款及当地法律法规。严禁用于批量滥用、恶意竞争、账号盗用、诈骗、骚扰，以及生成或传播违法、暴力、色情或涉及未成年人的内容；使用者自行承担全部风险与责任。

<p align="center">
  <a href="https://github.com/haodahao11/chatgptapi">本项目 GitHub 仓库</a>
</p>

## 快速部署

### 一键安装

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo bash
```

安装时可选择 SQLite、本地 PostgreSQL 18 容器或已有 PostgreSQL URL。SQLite 无需额外配置；本地 PostgreSQL 由 Compose 自动启动并持久化。

固定安装 `v3.3.43`：

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/v3.3.43/deploy/install.sh | sudo bash -s -- --branch v3.3.43
```

已有 Compose 部署需要固定本版镜像时，在 `.env` 中设置 `CHATGPT2API_IMAGE=ghcr.io/haodahao11/chatgptapi:v3.3.43`，再执行 `docker compose pull app` 和 `docker compose up -d app`。请先确认该版本镜像已构建并推送完成；私有仓库或私有镜像需要具备相应读取权限。

### Docker Compose

默认使用 SQLite：

```bash
git clone https://github.com/haodahao11/chatgptapi.git
cd chatgptapi
cp .env.example .env
# 编辑 .env，为 CHATGPT2API_AUTH_KEY 设置私有密钥
test -f config.json || printf '{}\n' > config.json
docker compose up -d
```

| 入口            | 地址                       |
| :-------------- | :------------------------- |
| 管理控制台      | `http://localhost:3000`    |
| OpenAI 兼容 API | `http://localhost:3000/v1` |
| 数据目录        | `./data`                   |

`.env` 中的 `CHATGPT2API_AUTH_KEY` 优先于 `config.json` 的 `auth-key`。Compose 使用独立运行时卷支持控制台在线更新；控制台设置、账号、用户密钥、调用日志和指标写入 Application Database。不要提交本地 `.env`、`config.json` 或 `data/`。

登录管理员账号后，点击顶部版本号可检查更新。标准 Compose 部署支持控制台在线更新；发现新版本时也可复制手动镜像更新命令，在项目目录先拉取镜像、确认成功后再重建服务。命令仅供复制，不会授予应用 Docker 控制权限。PostgreSQL Compose 和自定义部署请按[部署文档](./docs/deployment.md)选择对应命令。

### PostgreSQL 18

在 `.env` 中设置 `POSTGRES_PASSWORD`，再叠加 PostgreSQL Compose：

```bash
docker compose -f docker-compose.yml -f docker-compose.postgres.yml up -d
```

该模式使用 `postgres:18-alpine` 和命名卷持久化数据，默认不暴露数据库端口。连接已有 PostgreSQL 时直接设置：

```env
DATABASE_URL=postgresql://user:password@host:5432/database
```

完整的升级、备份、PostgreSQL 和故障排查说明见 [部署文档](./docs/deployment.md)。

## 核心能力

通用 UI 组件、主题和基础交互来自 [yukkcat/nanocat-ui](https://github.com/yukkcat/nanocat-ui)；本项目负责业务页面、后端状态投影和产品流程。

|       | 领域       | 能力                                                                                                           |
| :---: | :--------- | :------------------------------------------------------------------------------------------------------------- |
|   🔌   | API 网关   | Chat Completions、Responses、Messages、搜索、图片生成、图片编辑、PPT / PSD 与统一可编辑文件任务                |
|   💬   | 对话画图   | 文本对话、联网搜索、文生图、图生图、多图参考、局部编辑、Markdown、代码高亮、引用来源和推理强度                 |
|   👥   | 账号管理   | 手动添加、OAuth、Access Token、Session JSON、CPA、远程 CPA、Sub2API 导入，以及搜索、筛选、分组、导出和批量处理 |
|   🔑   | 凭证与额度 | 独立展示 AT / RT 状态，支持 RT 刷新 AT、套餐与额度同步、用户密钥独立对话/画图额度和并发限制、异常账号处置 |
|   ⚙️   | 调度与并发 | 多账号选择、账号处理并发、单账号图片并发、多图并行、失败换号、额度与限流状态管理                               |
|   🌐   | 代理出口   | 账号代理、账号组代理、多出口代理组、节点图片并发、轮换间隔、默认出口、备用出口和连通性检测                     |
|   📊   | 日志与监控 | 调用日志、活跃请求、最近完成、慢请求、账号切换、出口信息、图片步骤状态、失败定位、脱敏对内错误和合并刷新                         |
|   🖼️   | 图片与文件 | 本地 / WebDAV / 多 R2 目标 / CF 图床，支持 GIF / SVG 实际格式、图库、标签、缩略图、下载、ZIP、清理、PPT / PSD 产物和可选图片放大 |
|   ✨   | 提示词库   | 本地提示词资产、云端来源同步、分类选择和更新状态管理                                                           |
|   💾   | 数据与备份 | SQLite、PostgreSQL 18、手动设置 JSON 备份、保留策略，以及调用趋势、成功率和模型统计                                       |
|   🖥️   | 管理控制台 | 概览、账号、代理、日志、实时监控、图片、生图与独立对话历史、上游模型管理、系统设置和版本检查；支持在线更新或复制 Compose 镜像更新命令 |

日志详情分别展示对外错误和管理员对内错误；每次失败尝试均可展开并复制内部诊断，包括已采集的原始异常、错误码、状态码和限长调用堆栈，后续尝试成功仍保留前次诊断。旧日志只能展示此前保存的信息。实时监控打开运行中详情后，自动刷新将汇总与该详情合并为一次请求，步骤状态随原日志一次保存。

GIF 请求下载到非 GIF 内容时返回独立错误码 `image_output_format_mismatch`；管理员可在对内错误中查看期望格式、实际格式和文件字节数，用户端保持通用报错。

“系统设置 → 基础配置”可分别设置图片、日志的保留时长（小时）和清理间隔（分钟）；两项间隔默认 30 分钟，最少 1 分钟。保存清理策略后，对应类型立即按新策略执行一轮，后续按各自间隔调度，无需重启。CF 图床管理记录跟随图片保留时长和清理间隔，关联标签、缩略图缓存一并移除，图床原图保留。清理预览单独统计 CF 图床记录，不增加图床请求。

## v3.3.43 更新

- 普通 API 调用统一使用额度预留对象续期、结算与失败释放，避免额度回调依赖已移除的旧结算接口。

## v3.3.42 更新

- 修复生图任务提交时额度预留对象被误写入 JSON、导致接口返回 HTTP 500 的问题；持久化只保存预留编号，任务执行和失败退额继续使用原额度预留对象。

## v3.3.41 更新

- 大图输入采用有界内存与临时文件分流，上传、Base64、data URL 和远程图片统一进入可重复读取的图片输入对象；任务队列接管临时文件，任务结束或异常时清理，避免多张大图同时常驻内存。
- 图片输入按逐张读取与上传处理，保留原有格式、图床和放大处理链路。

## v3.3.40 更新

- 系统设置基础配置增加上游模型管理，可按账号来源 / 套餐手动获取模型，分别启用对话和生图模型；`/v1/models` 只返回启用项。
- 新发现模型默认启用并高亮至保存成功，未启用模型默认折叠；模型名称随系统设置 JSON 备份导出并可在导入时恢复。
- 已达到并发上限的用户 Key 请求在解析请求体前早拒绝；图片违规冷却也在生图请求入口提前检查，减少无效请求处理和并发池压力。

## v3.3.39 更新

- 生图与改图恢复图片质量选择：自动、低、中、高，默认中。
- 图片格式选择按 JPG、WebP、PNG、GIF、SVG 排列，默认 JPG，所选格式会显式随请求发送。

## v3.3.38 更新

- 服务端输入图片 URL 通过直连下载器获取，不使用图片生成代理出口；既有公网校验、下载限制和图片存储/图床网络行为保持不变。
- 生图历史的新会话提示使用“新生图”；切换历史时按需恢复当前会话的参考图。
- Chat Completions 与 Responses 缓存按协议隔离，避免相同输入命中不兼容响应。

## v3.3.37 更新

- 生图和对话使用相互独立的历史列表、当前会话及删除/清空操作；升级后已有会话保留在生图历史，对话历史从空白开始。

## v3.3.36 更新

- 底部模式入口按导航分流：生图页固定显示“画图”，不再展开模式菜单；对话页保留对话、搜索和文件选项，不显示画图选项。

## v3.3.35 更新

- 登录页展示十七公益站及新的提示文案，左侧品牌调整为十七公益。
- 生图、对话拆分为独立导航，保留原有功能及模式切换。
- 单次图片数量上限支持 1–99，默认 4；前端移除手动输入，仅提供配置范围内的点击选项。
- API 请求的图片数量超过配置上限时，自动按上限执行；未传数量仍按 1，非法输入仍报参数错误。

## v3.3.34 更新

- 图片参考上传限制为 PNG、JPEG/JPG、GIF，并校验文件内容签名；不支持或内容无效的图片会在前端提示具体原因。

## v3.3.33 更新

- 文本对话会在归一化和缓存前清除较早轮次中的图片、data URL 和文件载荷，保留历史文字；当前用户消息仍可携带图片和文件。
- 对话图片上传触发上游文件限流时，正确标记限流账号，并按最大尝试账号数切换。

## v3.3.32 更新

- 修复对话附件识别遗漏 `attachment_id` 的问题，附件上传触发限流时可以正确标记账号并按最大尝试账号数切换。

## v3.3.31 更新

- 修复上游图片额度提示包含“今天 / 明天 / 后天”恢复时间时的时区名称未导入问题，避免恢复时间解析阶段触发 `NameError` 并返回 500。

## v3.3.30 更新

- 账号管理增加“对话/文件”状态列，显示文件上传是否受限及预计恢复时间。文件上传冷却只影响带附件的对话，普通对话和图片生成仍可使用该账号；附件上传限流后按最大尝试账号数切换。
- 上游明确提示图片额度不足及恢复时间时，账号图片额度立即记为 0 并进入限流状态；到期后通过现有额度复核流程确认恢复。
- 文件上传限流未提供恢复时间时，首次采用 15 小时兜底，后续采用 9 小时兜底；上游给出可解析恢复时间时优先采用上游时间。

## v3.3.29 更新

- “系统设置 → 基础配置 → 用户 Key 违规冷却”增加总开关，默认开启；连续违规触发次数和冷却时长继续由系统统一配置，不再由每个 Key 单独启停。
- 总开关关闭时，所有 Key 停止违规累计和图片调用拦截，Key 页面隐藏违规状态列；开启时状态显示为“未违规”或“违规中”，管理员可通过状态开关单独解除，也可批量解除。

## v3.3.28 更新

- “系统设置 → 基础配置 → 用户 Key 违规冷却”支持保存触发次数和冷却分钟数，默认连续 3 次明确违规后限制图片调用 10 分钟；用户 Key 的独立开关默认关闭，支持单个及批量开启、关闭、解除冷却并清零。
- 密钥列表展示违规次数、恢复时间和最近违规诊断。只统计最终明确的内容违规，普通故障不计数，成功出图清零；普通对话不受影响，不限并发的 Key 同样受冷却约束。冷却返回 `image_policy_cooldown`、剩余等待时间及 `Retry-After`，到期自然恢复。
- 冷却计数与额度原子结算共用持久化写入，重复结算不重复累计，管理员解除后旧在途请求不会再次触发限制；复用管理接口返回状态，不新增前端轮询或后台解封任务。
- 图片上游限流识别恢复时间和可信工具的等待提示，复用账号恢复字段；冷却窗口内跳过无效核验，到期通过现有预检确认恢复，避免误删暂时限流账号。
- 图片流式调用补齐迭代器与连接收尾、响应发送超时和图片执行期限，保留已产出图片及实际用量；实时监控区分发送响应、连接清理和剩余任务收尾阶段，便于定位长时间占用。

### v3.3.27 当前并发展示

- 用户密钥列表的并发列显示“当前占用 / 上限”，例如 `2 / 4`，达到上限显示 `4 / 4 · 已满`；不限并发显示“不限”。
- 占用读取自实际准入使用的共享计数，包含排队、执行及待释放占位。数字是本次列表刷新的快照，点击“刷新密钥”更新；读取异常明确显示“读取失败”，不会误显示为零。
- 复用已有分页请求，每页最多增加一次按主键批量只读查询；不增加 HTTP 请求、自动轮询、后台线程或计数写入。空页和全部不限并发时跳过计数查询。

### v3.3.26 并发释放修复

- 补齐普通调用与流式响应的用户 Key 并发清理，成功、异常、发送失败和连接取消均进入释放流程；只有释放确认后才标记清理完成。
- 并发释放失败复用现有有界补偿执行器，按 1、2、4 秒退避重试；复用每 60 秒恢复调度，单次最多核对 128 个本实例占位，分批回收已结束请求的残留，不增加上游 API 请求。
- 密钥状态读取失败或密钥不存在时返回相应错误，避免误报并发已满。其他存活实例的占位和旧版本无请求归属的历史计数保持原样，避免误释放活动请求。

### 已有管理与性能优化

- 用户秘钥移至账号管理下方的独立导航，列表使用后端分页，筛选、额度汇总、跨页批量操作和 TXT 导入导出保留；鉴权使用进程内 ID、哈希索引。
- 图片账号按剩余额度预占并发预算；Key 结算支持有界重试和实例租约恢复，已知结果按实际数量结算，结果不明时保留待核对额度。
- 图片任务合并展示进度写盘，关键状态仍立即保存；概览图表按需加载，日志分批清理，附件分块上传，可编辑文件任务使用有界队列。

“系统设置 → 设置备份”仅手动导出和导入配置 JSON，包含已保存的参数、API 地址及密码、图片存储目标、CPA/Sub2API 连接、提示词源开关、分组配置，以及已启用 / 已发现的对话和生图模型清单；不包含账号、用户 Key、图片、附件、任务、日志、部署环境变量或管理员登录 Key。账号和 Key 请在各自管理页面导出。旧 R2 全量备份及定时调度已移除，历史云端备份保留。

**配置备份包含明文凭据，请妥善保管。** 导入按 ID 合并，并保留目标环境中未在备份内的连接；如果提示“配置已保存，但运行配置刷新失败”，请检查服务日志并重启服务，避免重复导入。

## 架构

```mermaid
flowchart LR
  Client["兼容 API 客户端"] --> API["/v1 兼容 API"]
  User["管理员 / Web 用户"] --> Console["Vue 管理控制台"]
  API --> Services["业务服务"]
  Console --> AdminAPI["/api 管理接口"]
  AdminAPI --> Services
  Services --> Scheduler["账号调度与代理出口"]
  Scheduler --> Upstream["ChatGPT Web"]
  Services --> AppDB["Application Database<br/>SQLite / PostgreSQL 18"]
  Services --> Assets["图片与生成文件<br/>本地 / WebDAV / 多 R2 目标 / CF 图床"]
  Services --> Monitor["进程内实时监控"]
  Services --> Backup["系统设置 JSON 导入导出"]
```

Application Database 保存账号、用户密钥、设置、日志和指标；图片与生成文件使用独立文件存储。详见 [存储架构](./docs/storage-architecture.md)。

## API

所有 AI 接口使用 Bearer Key：

```http
Authorization: Bearer <auth-key>
```

| 接口                                | 方法         | 说明                                                 |
| :---------------------------------- | :----------- | :--------------------------------------------------- |
| `/v1/models`                        | `GET`        | 返回与控制台一致的模型目录，默认聊天模型为 `gpt-5.6`、`auto` |
| `/v1/chat/completions`              | `POST`       | 文本、搜索和图片场景的 Chat Completions 入口         |
| `/v1/responses`                     | `POST`       | 支持文本、搜索和图片工具调用的 Responses 入口        |
| `/v1/messages`                      | `POST`       | Anthropic Messages 兼容入口                          |
| `/v1/search`                        | `POST`       | 返回回答、引用来源和搜索结果                         |
| `/v1/images/generations`            | `POST`       | 图片生成，支持 `n=1..4`                              |
| `/v1/images/edits`                  | `POST`       | multipart、远程 URL、base64、data URL 和多参考图编辑 |
| `/v1/editable-file-tasks`           | `GET / POST` | 创建与查询 PPT / PSD 可编辑文件任务                  |
| `/v1/editable-file-tasks/{task_id}` | `DELETE`     | 删除当前密钥所属任务                                 |
| `/v1/ppt/generations`               | `POST`       | PPT 任务快捷入口                                     |
| `/v1/psd/generations`               | `POST`       | PSD 任务快捷入口                                     |
| `/files/{file_path}`                | `GET`        | 公开下载随机存储路径下的生成文件                     |

文件任务的创建、查询和删除按 API Key 隔离；任务返回的 `/files/...` 链接与生成图片一样无需鉴权，持有链接即可下载。公开下载会校验路径及文件类型，拒绝路径穿越。

<details>
<summary>Chat Completions 示例</summary>

```bash
curl http://localhost:3000/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{"model":"gpt-5","messages":[{"role":"user","content":"介绍一下这个项目"}],"stream":true}'
```

</details>

<details>
<summary>图片生成示例</summary>

```bash
curl http://localhost:3000/v1/images/generations \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <auth-key>" \
  -d '{"model":"gpt-image-2","prompt":"一只漂浮在太空里的猫，电影感光影","n":1,"response_format":"b64_json"}'
```

</details>

实际可用模型以上游账号和 `/v1/models` 返回值为准。

## 关键配置

| 配置                             | 默认值       | 用途                                                                                     |
| :------------------------------- | :----------- | :--------------------------------------------------------------------------------------- |
| `CHATGPT2API_AUTH_KEY`           | 必填         | 管理员和默认 API Key，环境变量优先于 `config.json`                                       |
| `DATABASE_URL`                   | SQLite       | Application Database 连接；未设置时使用 `data/chatgpt2api.db`                            |
| `CHATGPT2API_BASE_URL`           | 当前服务地址 | 生成对外可访问的图片和文件 URL                                                           |
| `CHATGPT2API_THREAD_TOKENS`      | `120`        | 后端同步工作线程并发容量，只要求正整数且不设固定最高值；账号、代理和上游仍有各自并发限制 |
| `account_processing_concurrency` | `30`         | 账号导入、刷新、同步和批量处理容量                                                       |
| `image_account_concurrency`      | `1`          | 单账号图片并发上限，可设置为 1–3                                                         |
| `image_stream_timeout_secs`      | `80`         | 图片上游 SSE / HTTP 流最长等待时间                                                       |
| `image_poll_timeout_secs`        | `60`         | 图片结果解析与轮询最长等待时间                                                           |
| `log_retention_hours`            | `24`         | 调用日志自动保留小时数                                                                   |

其余设置通过控制台维护。配置项的权威默认值与约束以当前接口投影为准。

## 效果展示

<table width="100%">
  <tr><td width="50%"><img src="docs/images/1.png" alt="控制台截图 1"></td><td width="50%"><img src="docs/images/2.png" alt="控制台截图 2"></td></tr>
  <tr><td width="50%"><img src="docs/images/3.png" alt="控制台截图 3"></td><td width="50%"><img src="docs/images/4.png" alt="控制台截图 4"></td></tr>
  <tr><td width="50%"><img src="docs/images/5.png" alt="控制台截图 5"></td><td width="50%"><img src="docs/images/6.png" alt="控制台截图 6"></td></tr>
</table>

## 本地开发

```bash
# 后端：Python 3.13 + uv
uv sync
uv run main.py

# 前端：Node.js + npm
cd web-vue
npm install
npm run dev
```

默认开发地址为 `http://localhost:5173`，后端接口由 Vite 开发代理转发。

## 文档

| 文档                                               | 内容                                 |
| :------------------------------------------------- | :----------------------------------- |
| [文档索引](./docs/README.md)                       | 当前架构与维护文档入口               |
| [部署与运维](./docs/deployment.md)                 | Docker、PostgreSQL、升级、备份与排障 |
| [存储架构](./docs/storage-architecture.md)         | Application Database 与文件存储边界  |
| [控制台架构](./docs/control-panel-architecture.md) | 前后端职责、业务投影与交互状态       |
| [图片失败处理](./docs/image-failure-handling.md)   | 图片失败分类、重试与账号处置         |
| [上游 SSE](./docs/upstream-sse-conversation.md)    | 会话与流式解析边界                   |

文档与实现冲突时，以当前代码、测试和公开接口契约为准。

## 许可证

本仓库当前版本以 [GNU Affero General Public License v3.0](./LICENSE)（`AGPL-3.0-only`）发布。修改后通过网络提供服务时，须按协议向服务用户提供对应源码。

源自 [basketikun/chatgpt2api](https://github.com/basketikun/chatgpt2api) 的代码继续保留原 MIT 版权与许可声明，详见 [NOTICE](./NOTICE)。此前已按 MIT 发布的版本仍适用其原许可证。

## 本项目贡献者

<a href="https://github.com/haodahao11/chatgptapi/graphs/contributors">
  <img alt="ChatGPT2API Contributors" src="https://contrib.rocks/image?repo=haodahao11/chatgptapi" />
</a>

## 原版项目与贡献者

本项目基于 [basketikun/chatgpt2api](https://github.com/basketikun/chatgpt2api) 演进。感谢原项目作者与所有贡献者：

<a href="https://github.com/basketikun/chatgpt2api/graphs/contributors">
  <img alt="Contributors" src="https://contrib.rocks/image?repo=basketikun/chatgpt2api" />
</a>

## 项目地址

- GitHub：[https://github.com/haodahao11/chatgptapi](https://github.com/haodahao11/chatgptapi)

# 更新日志

## 3.3.47 - 数据目录权限修复

### [修复]

- 修复安装脚本创建的数据目录未设置容器用户权限，导致 SQLite 报 `unable to open database file: out of memory (14)` 的问题。
- 安装脚本现在会将 `data/` 所有者设置为容器用户 `chatgptapi`（UID `100`、GID `101`），并保留已有数据库文件。

## 3.3.46 - 面板一键更新

### [新增]

- 管理面板“立即更新”会启动独立的一次性更新容器，自动执行 `docker compose pull && docker compose up -d`，并在服务重建后自动刷新页面。
- 更新任务状态持久化到 SQLite，并在部署目录写入状态文件，服务重启后可以恢复更新结果。
- Docker 镜像加入 Docker CLI 和 Compose 插件，支持由主服务发起宿主机 Compose 更新。

### [优化]

- 安装脚本自动写入部署目录和 Docker socket GID，Compose 配置挂载 Docker socket 与部署目录。
- 更新任务展示拉取镜像、安装更新和完成状态；拉取或重建失败时返回具体错误信息。

## 3.3.45 - 账号批量导入与额度同步

### [优化]

- 账号 JSON、完整备份、Session、CPA 和 Sub2API 导入按数量与请求体大小自动分批，避免大批量账号导入超过请求限制。
- 管理 JSON 请求体上限提高到 32 MiB，超限时返回明确提示；账号导入返回实际处理的账号 ID，后续同步和额度刷新可以覆盖全部导入批次。
- 账号导入支持目标分组配置，`__ungrouped__` 会明确写入未分组状态。
- 普通 JSON、完整备份、Session、CPA 和 Sub2API 导入统一解析嵌套 Access Token、Refresh Token、ID Token，并保留已有账号生命周期字段。
- CPA、Sub2API 和 Session 导入统一继承账号来源、套餐类型和凭据字段，避免不同导入入口产生不一致账号记录。
- 额度同步兼容 `image_gen`、`image_generation`、`image`、`images` 及字符串额度和多种重置时间字段。

### [修复]

- 修复账号数量较多时导入返回 `400 Bad Request` 或“请求内容无效”的问题。
- 修复重复导入账号时，缺失字段可能覆盖已有额度、状态和运行诊断的问题。
- 修复部分额度字段格式同步成功后仍显示为“未知”的问题。

## 3.3.44 - Go 重构版本

### [新增]

- 使用 Go 服务替代 Python 运行时。
- 保留 Vue 管理面板和 OpenAI 兼容 API。
- 提供 Docker 镜像、Compose 配置和一键安装脚本。
- 管理面板版本检测读取 `haodahao11/chatgptapi` Release，并提供 Docker Compose 镜像更新方式。

### [优化]

- 管理员密钥不再要求 `sk-` 前缀，以兼容原有 Docker 部署。用户密钥继续使用 `sk-` 前缀。
- 使用 `/app/data` 持久化 SQLite、图片、附件和日志，容器更新不覆盖数据。
- 默认线程池容量保持 120，可通过系统设置动态修改。
- Docker 版本升级保留 Go 部署使用的 `.env` 与 `data/` 文件，并移除仓库内本地启动入口。
- 用户密钥备份沿用 Python 版 TXT 的 12 列格式，支持跨版本导入。
- User Key 按并发上限独立执行令牌桶限速，额度在上游请求前原子预留；异步生图排队时不占并发名额，worker 调用上游期间持有并发名额。

### [修复]

- 修复 Go 管理接口与模型 API 并发容量不共享的问题。
- 明确提示 Python 与 Go 数据库尚不兼容，避免将文件保留误认为已完成数据导入。

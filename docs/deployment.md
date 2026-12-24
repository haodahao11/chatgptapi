# 部署与升级

Status: current

## 首次 Docker 部署

执行 `deploy/install.sh`。脚本会创建安装目录、生成管理员密钥、写入 `.env`，然后拉取并启动 Docker 镜像。管理员密钥不要求 `sk-` 前缀，用户 Key 仍使用 `sk-` 前缀。

## 数据持久化

运行数据位于安装目录的 `data/`，包括 SQLite、图片、附件、日志和任务恢复信息。该目录不进入 Git，也不写入镜像。

## 版本升级

在安装目录执行：

```bash
docker compose pull
docker compose up -d
```

升级不会覆盖 `.env` 和 `data/`。如果需要回滚，将 `CHATGPT2API_IMAGE` 改为旧版本 tag 后重新执行 `docker compose up -d`。

只要安装目录已经存在 Go 数据库 `data/go-admin.db`，再次运行安装脚本会复用 `.env` 中的 `CHATGPT2API_AUTH_KEY` 或 `CHATGPT2API_GO_API_KEY`，管理员 Key 保持不变。只有首次部署、没有已有 Go 配置时才会生成新 Key。

## 从 Python 版本升级

在旧安装目录运行新版 Docker 安装脚本前，请先从 Python 管理面板导出需要保留的账号、用户密钥和设置。Go 使用 `data/go-admin.db`，Python 默认使用 `data/chatgpt2api.db`，两者结构不同。Go 不会读取或迁移 Python SQLite 数据库。若旧版本使用 `DATABASE_URL` 外部数据库，Go 也不会自动读取或修改该库。

用户密钥 TXT 备份采用相同的 12 列字段顺序，Python 导出的文件可导入 Go，Go 导出的文件也沿用该格式。切换后请在 Go 面板导入用户密钥 TXT，并复核导入数量及额度、权限、状态。账号与系统设置应使用各自页面提供的导出/导入功能。

版本检测读取 `CHATGPT2API_RELEASE_REPOSITORY` 对应 GitHub 仓库的最新 Release。管理面板只提示镜像更新方式，不在容器内替换程序或访问宿主 Docker socket。

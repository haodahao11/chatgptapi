# 部署与升级

Status: current

## 首次 Docker 部署

执行 `deploy/install.sh`。脚本默认交互式询问部署目录、端口、线程池容量和管理员密钥；管理员密钥留空会自动生成随机密钥。脚本会创建安装目录、将 `data/` 所有者设置为容器用户 `chatgptapi`（UID `100`、GID `101`）、写入 `.env`，自动配置 Docker socket GID 和面板一键更新，然后拉取并启动 Docker 镜像。管理员密钥不要求 `sk-` 前缀，用户 Key 仍使用 `sk-` 前缀。

非交互部署可使用 `NON_INTERACTIVE=1`，自动化切换同名旧容器可使用 `--yes`。脚本检测到旧 `docker run` 容器时会先提示，`data/` 不会被删除。

## 数据持久化

运行数据位于安装目录的 `data/`，包括 SQLite、图片、附件、日志和任务恢复信息。该目录不进入 Git，也不写入镜像。

## 版本升级

新版支持在管理面板版本弹窗点击“立即更新”。服务会启动一个独立的一次性更新容器，由它执行 `docker compose pull && docker compose up -d`；主容器重建期间更新流程不会中断，服务恢复后页面会自动刷新。

一键更新要求 Compose 配置挂载 `/var/run/docker.sock` 和实际部署目录，并写入 Docker socket 的 GID。`deploy/install.sh` 会自动完成这些配置，默认安装目录为 `/opt/chatgpt2api`；自定义目录使用 `INSTALL_DIR` 执行安装脚本。旧版 `v3.3.45` 需要先重新执行一次安装脚本完成引导，脚本会保留已有 `.env` 和 `data/`。

也可以在安装目录手动执行：

```bash
docker compose pull
docker compose up -d
```

升级不会覆盖 `.env` 和 `data/`。如果需要回滚，将 `CHATGPT2API_IMAGE` 改为旧版本 tag 后重新执行 `docker compose up -d`。设置 `CHATGPT2API_UPDATE_ENABLED=false` 可以关闭面板一键更新接口。挂载 Docker socket 会赋予容器较高的宿主机权限，请保护管理员密钥。

只要安装目录已经存在 Go 数据库 `data/go-admin.db`，再次运行安装脚本会复用 `.env` 中的 `CHATGPT2API_AUTH_KEY` 或 `CHATGPT2API_GO_API_KEY`，管理员 Key 保持不变。只有首次部署、没有已有 Go 配置时才会生成新 Key。

## 从 Python 版本升级

在旧安装目录运行新版 Docker 安装脚本前，请先从 Python 管理面板导出需要保留的账号、用户密钥和设置。Go 使用 `data/go-admin.db`，Python 默认使用 `data/chatgpt2api.db`，两者结构不同。Go 不会读取或迁移 Python SQLite 数据库。若旧版本使用 `DATABASE_URL` 外部数据库，Go 也不会自动读取或修改该库。

用户密钥 TXT 备份采用相同的 12 列字段顺序，Python 导出的文件可导入 Go，Go 导出的文件也沿用该格式。切换后请在 Go 面板导入用户密钥 TXT，并复核导入数量及额度、权限、状态。账号与系统设置应使用各自页面提供的导出/导入功能。

版本检测读取 `CHATGPT2API_RELEASE_REPOSITORY` 对应 GitHub 仓库的最新 Release。管理面板通过独立的一次性更新容器调用宿主机 Docker Compose 完成镜像更新。

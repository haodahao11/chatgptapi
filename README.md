# ChatGPTAPI Go

ChatGPTAPI 的 Go 重构版本，提供 OpenAI 兼容接口和管理面板。账号管理、对话、生图、日志、设置、用户密钥和图片存储等主要功能保持原项目行为。

## 快速部署

```bash
curl -fsSL https://raw.githubusercontent.com/haodahao11/chatgptapi/main/deploy/install.sh | sudo bash
```

首次安装会生成管理员密钥，并保存到安装目录 `.env`。管理员密钥不要求 `sk-` 前缀。数据保存在安装目录的 `data/`，更新镜像或重新创建容器不会删除该目录。

## Docker 更新

```bash
cd /opt/chatgptapi
docker compose pull
docker compose up -d
```

发布版本使用 `v*` Git tag 构建镜像。现有数据目录和 `.env` 不属于镜像内容，升级时会继续复用。

从 Python 版本切换时，请先在旧面板导出需要保留的数据。Go 与 Python 的数据库结构不同，旧数据库不会自动导入，详见 `docs/deployment.md`。

## 用户密钥额度与调用限制

用户密钥可分别设置对话额度、画图额度和并发上限。请求发往上游前会原子预留所需额度，因此并发请求不会因为同时通过余额检查而超出剩余额度；生图请求会按最终生图数量预留额度。

并发上限只计算正在执行上游调用的请求。异步生图排队时不占用 User Key 并发名额，worker 即将调用上游时才申请名额，并在任务完成、失败或报错后释放。

每个 User Key 的速率限制按并发上限独立计算。并发上限为 `N` 时，令牌桶容量为 `N`，每秒补充 `N` 个令牌，允许突发 `N` 次请求；设为 `0` 时不限制并发和速率。触发并发、额度或速率限制时，请求会在调用上游前被拒绝。

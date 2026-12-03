# Go 运行与回滚

本地开发与容器命令见 [项目 README](../../README.md)。Go 使用既有 `/data/email2api.db` 和 `EMAIL2API_TOKEN`。Docker 镜像支持 Linux amd64 和 arm64，容器以 UID/GID `1000:1000` 运行。

## 升级与回滚

1. 保留当前 Node 镜像的不可变标签或摘要。用 Compose 本地镜像部署时，可运行 `docker image tag email2api:local email2api:node-rollback`。
2. 停止 Node 后备份数据卷，再用同一个卷、Token 和端口启动 Go。沿用卷名时使用原 Compose 项目名。对仍有 WAL 的快照，保留和数据库配套的 WAL 文件。
3. 回滚时先停止 Go，再用同一个卷、Token 和端口启动已保留的 Node 镜像。Compose 本地部署可运行 `docker image tag email2api:node-rollback email2api:local`，然后运行 `docker compose up -d --no-build`。数据库应始终由单个实例打开。

在本地用源码启动 Node 基线时，先停止 Go 并保留相同环境变量，再在仓库根目录运行。

```sh
npm run build -w @email2api/shared
npm run build -w @email2api/web
npm run build -w @email2api/server
npm run start -w @email2api/server
```

## 验收范围

在仓库根目录运行 `npm ci` 和 `go -C apps/server-go test -race ./...`。测试用独立 SQLite 副本对照 20 个 HTTP API 入口，覆盖真实回环 IMAP 登录、文件夹列表及保存、同步触发、SMTP 连接失败和 SSE 握手与心跳。已读、附件下载的对照覆盖 404，邮件成功路径、部分成功、取消和 TLS 使用 Go 的独立回环协议测试。另有 Node→Go→Node→Go 数据读写、旧版 `email2api.db` 表结构、旧游标、WAL 和密文损坏测试。

- 兼容范围从改名后的 `email2api.db` 开始。改名前的 `imap2api.db` 使用不同的密钥命名空间，需要单独的迁移方案。
- 接收邮件与 Node 一样处理前 8 个正文 MIME 部件。每封邮件的正文在传输编码、解码和转换成 UTF-8 后各有 32 MiB 上限。同步期间正文加密暂存到系统临时目录，元数据在内存暂存，上限为每个文件夹 32 MiB。同步失败时保留已有缓存。附件仍按需单独下载。
- 系统文件夹沿用 Node 的独立会话。发现阶段分到轮询组的自定义文件夹共享 STATUS 连接。原有 IDLE 会话在重连时降级，可继续用该独立会话轮询。
- Go 使用 `go-imap/v2` beta。缺少 SPECIAL-USE 属性时，文件夹名称推断可能与 ImapFlow 不同。服务商的文件夹发现、连接协商和 IDLE 行为需用实际账号验收。Go 要求明文端口通过 STARTTLS 后再认证，并校验证书。
- 合成数据和回环协议测试覆盖本地与容器行为。上线前需用实际数据卷备份副本演练回滚，并在实际服务商上验证 IMAP 和 SMTP。

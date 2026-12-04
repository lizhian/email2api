# Go 运行与回滚

本地开发与容器命令见 [项目 README](../../README.md)。PocketBase 将运行数据写入 `/data/email2api-pocketbase`，并使用现有的 `EMAIL2API_TOKEN` 派生加密密钥。Docker 镜像支持 Linux amd64 和 arm64，容器以 UID/GID `1000:1000` 运行。

## 升级与回滚

1. 保留当前镜像的不可变标签或摘要。用 Compose 本地镜像部署时，可运行 `docker image tag email2api:local email2api:rollback`。
2. 停止服务后备份数据卷，再用同一个卷、Token 和端口启动新镜像。沿用卷名时使用原 Compose 项目名。对仍有 WAL 的快照，保留和数据库配套的 WAL 文件。
3. 新版首次启动会从既有 `/data/email2api.db` 导入数据，包括 WAL 中已提交的记录。迁移成功后检查原 API 和 PocketBase 后台。源数据库保留为升级前快照，导入失败时可修复原因后重新启动。
4. 回滚时先停止服务，使用已保留的镜像、原数据卷和 Token。Compose 本地部署可运行 `docker image tag email2api:rollback email2api:local`，然后运行 `docker compose up -d --no-build`。旧版本只读取升级前的快照。需要再次导入回滚后产生的数据时，先备份整卷并将现有 PocketBase 数据目录移出，再启动新版。运行服务应始终只有一个实例使用该数据卷。

## 验收范围

在仓库根目录运行 `go -C apps/server-go test -race ./...`。兼容性测试以历史 API 响应和合成 SQLite 数据为固定样本，覆盖 20 个 HTTP 入口、旧表结构、加密格式、游标、WAL 恢复和密文损坏。回环协议测试覆盖 IMAP 和 SMTP 的连接、同步、已读、附件、部分成功和取消。

- 兼容范围从改名后的 `email2api.db` 开始。改名前的 `imap2api.db` 使用不同的密钥命名空间，需要单独的迁移方案。
- 接收邮件处理前 8 个正文 MIME 部件。每封邮件的正文在传输编码、解码和转换成 UTF-8 后各有 32 MiB 上限。同步期间正文加密暂存到系统临时目录，元数据在内存暂存，上限为每个文件夹 32 MiB。同步失败时保留已有缓存。附件按需单独下载。
- 系统文件夹使用独立会话。发现阶段分到轮询组的自定义文件夹共享 STATUS 连接。原有 IDLE 会话在重连时降级，可继续用该独立会话轮询。
- Go 使用 `go-imap/v2` beta。服务商的文件夹发现、连接协商和 IDLE 行为需用实际账号验收。Go 要求明文端口通过 STARTTLS 后再认证，并校验证书。
- 合成数据和回环协议测试覆盖本地与容器行为。上线前需用实际数据卷备份副本演练回滚，并在实际服务商上验证 IMAP 和 SMTP。

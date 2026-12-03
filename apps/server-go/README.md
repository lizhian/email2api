# email2api Go 后端

使用 Go 1.26，设置现有的 `EMAIL2API_TOKEN`，再从仓库根目录运行：

```sh
cd apps/server-go
HOST=127.0.0.1 PORT=3000 EMAIL2API_DATA_DIR=/path/to/snapshot go run .
```

服务读取数据目录下的 `email2api.db`。默认地址为 `0.0.0.0:3000`，默认数据目录为 `/data`。新库的轮询间隔设置取自 `SYNC_INTERVAL_SECONDS`，默认 10 秒。

当前实现包含健康检查、Bearer Token 校验、账号列表和增删改及排序、系统设置读写、邮件列表和详情。数据库对照测试使用临时快照，验证 Node 可以重新打开 Go 写入后的账号、凭据和设置，并继续写入。

后续邮件迁移会接入 IMAP/SMTP 连接测试、文件夹发现与选择、同步会话的启停和轮询间隔更新。Go 当前保存主邮箱和别名变更，缓存邮件的重新分类留待共用分类器接入。设置降低缓存容量会立即裁剪本地缓存，裁剪和重分类的 `messages.changed` 以及连接状态的 `account.changed` 留待 SSE 接入。

在仓库根目录运行 `npm ci` 安装测试所需的 Node 依赖，然后在本目录运行 `go test -race ./...`。

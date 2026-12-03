# email2api Go 后端

使用 Go 1.26，设置现有的 `EMAIL2API_TOKEN`，再从仓库根目录运行：

```sh
cd apps/server-go
HOST=127.0.0.1 PORT=3000 EMAIL2API_DATA_DIR=/path/to/snapshot go run .
```

服务读取数据目录下的 `email2api.db`。默认地址为 `0.0.0.0:3000`，默认数据目录为 `/data`。新库的轮询间隔设置取自 `SYNC_INTERVAL_SECONDS`，默认 10 秒。

当前实现包含健康检查、Bearer Token 校验、账号管理、系统设置、邮件列表和详情、IMAP 连接测试、文件夹发现与保存、手动同步和 SSE。数据库对照测试使用临时数据库。

手动同步按账号保留上限和 IMAP 序号窗口读取元数据，确认 FETCH 完整后才提交缓存。主邮箱或别名变更会重新分类缓存。缓存变更通过 SSE 发送。自动 IDLE、轮询和重连会在后续接入。

在仓库根目录运行 `npm ci` 安装测试所需的 Node 依赖，然后在本目录运行 `go test -race ./...`。

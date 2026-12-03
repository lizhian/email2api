# email2api Go 后端

使用 Go 1.26，设置现有的 `EMAIL2API_TOKEN`，再从仓库根目录运行：

```sh
cd apps/server-go
HOST=127.0.0.1 PORT=3000 EMAIL2API_DATA_DIR=/path/to/snapshot go run .
```

服务读取数据目录下的 `email2api.db`。默认地址为 `0.0.0.0:3000`，默认数据目录为 `/data`。新库的轮询间隔设置取自 `SYNC_INTERVAL_SECONDS`，默认 10 秒。

当前实现包含 `GET /healthz`、`POST /api/v1/auth/verify`、`GET /api/v1/messages` 和 `GET /api/v1/messages/:id`。数据库对照测试使用独立快照，并验证 Node 可以重新打开 Go 处理后的数据库。

在仓库根目录运行 `npm ci` 安装测试所需的 Node 依赖，然后在本目录运行 `go test -race ./...`。

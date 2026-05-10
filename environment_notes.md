# 环境说明

- 项目语言:Go 1.22+(仓库内使用 1.23)
- Docker 基础镜像:`golang:1.23`
- 容器工作目录:`/app`
- 构建时会把项目根目录的仓库文件复制到 `/app`
- 不需要第三方依赖(仅使用标准库 `net/http`、`encoding/json`、`crypto/hmac`、`crypto/sha256`、`crypto/rand`、`sync`、`time`、`regexp`、`net/url`)
- 默认启动命令:`/app/server`(监听 `0.0.0.0:8795`,可用 `PORT` 环境变量覆盖)
- 默认验证命令:`go test ./...`
- HTTP 端点:`GET /health`、`GET|POST /endpoints`、`GET|PATCH|DELETE /endpoints/{id}`、`GET|POST /events`、`GET /events/{id}`、`GET /deliveries`、`GET /deliveries/{id}`、`POST /deliveries/{id}/retry`
- Dockerfile 会把 `/app` 初始化为 `main` 分支 Git 仓库,并创建一个初始提交

## 手动验证命令

```bash
docker build -t webhook-fanout-go .
docker run --rm -d -p 8795:8795 --name webhook-fanout-qc webhook-fanout-go
curl http://127.0.0.1:8795/health
curl http://127.0.0.1:8795/endpoints
# 注册一个新订阅(只订阅 order.* 事件)
curl -X POST http://127.0.0.1:8795/endpoints \
  -H 'content-type: application/json' \
  -d '{"url":"https://example.com/order-hook","event_types":["order.*"]}'
# 投递一条事件(会同步扇出到所有匹配的订阅)
curl -X POST http://127.0.0.1:8795/events \
  -H 'content-type: application/json' \
  -d '{"type":"order.paid","payload":{"order_id":"o-1","amount":99}}'
# 列出投递记录
curl http://127.0.0.1:8795/deliveries
docker stop webhook-fanout-qc
docker run --rm webhook-fanout-go go test ./...
docker run --rm webhook-fanout-go pwd
docker run --rm webhook-fanout-go git status --short
```

# webhook-fanout-go

Webhook 扇出 / 投递服务,把入站事件按事件类型扇出到所有订阅者,带 HMAC-SHA256 签名、
指数退避重试和死信状态。不依赖任何第三方包,仅使用 Go 标准库。

## 端点

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/health` | 返回 `{"ok":true}` |
| GET | `/endpoints` | 列出全部订阅者(按 `created_at` 升序) |
| POST | `/endpoints` | 注册订阅者。返回 201 + `{endpoint}` |
| GET | `/endpoints/{id}` | 查询单个订阅者 |
| PATCH | `/endpoints/{id}` | 局部更新,只允许改 `url` / `event_types` / `enabled`,`secret` 不允许通过 PATCH 修改 |
| DELETE | `/endpoints/{id}` | 删除订阅者,成功 204 |
| GET | `/events` | 列出事件(按 `created_at` 倒序) |
| POST | `/events` | 接收事件并立即扇出到所有匹配且启用的订阅者,返回 201 + `{event, deliveries}` |
| GET | `/events/{id}` | 查询单条事件 |
| GET | `/deliveries` | 列出投递记录,可按 `endpoint_id` / `event_id` / `status` 过滤 |
| GET | `/deliveries/{id}` | 查询单条投递 |
| POST | `/deliveries/{id}/retry` | 手动重投。`status=dead` 拒绝,其他状态再次发起一次投递 |

## 数据模型

`POST /endpoints` 请求体:

```json
{
  "url": "https://example.com/webhook",
  "secret": "可选,8 位以上;不传则自动生成",
  "event_types": ["user.*", "order.paid"],
  "enabled": true
}
```

字段说明:

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `url` | string | 是 | 必须是 `http://` 或 `https://` 开头的合法 URL |
| `secret` | string | 否 | HMAC 签名密钥,长度 ≥ 8;不传则自动生成 24 位 hex |
| `event_types` | string[] | 否 | 订阅过滤,空数组 = 订阅所有;支持精确匹配、`user.*` 前缀通配、`*` 全订阅 |
| `enabled` | bool | 否 | 默认 `true`,显式传 `false` 才禁用 |

`POST /events` 请求体:

```json
{
  "type": "user.created",
  "payload": {"user_id": "u-1", "email": "alice@example.com"}
}
```

`type` 必须形如 `lower_segment(.lower_segment)*`,例如 `user.created`、`billing.invoice_paid`。

## 投递语义

- 一个 Event 命中 N 个匹配且启用的 Endpoint,就生成 N 条 Delivery 同步发出。
- 单条 Delivery 失败转 `failed` 并写 `next_retry_at`(指数退避:`2^(attempts-1)` 秒,封顶 5 分钟)。
- `attempts >= 5`(常量 `MaxAttempts`)且仍失败,转 `dead`,不再允许 `POST /deliveries/{id}/retry`。
- 出站请求附带以下 header:
  - `Content-Type: application/json`
  - `User-Agent: webhook-fanout-go/1.0`
  - `X-Webhook-Signature: sha256=<hmac-sha256(secret, body)>`
  - `X-Webhook-Event-Id`、`X-Webhook-Event-Type`
- 出站 body 形如 `{"event_id":"...","type":"...","payload":...,"created_at":"..."}`

## 订阅过滤规则

| 模式 | 命中 | 不命中 |
| --- | --- | --- |
| `user.created` | `user.created` | `user.deleted` |
| `user.*` | `user.created`、`user.updated`、`user` | `useradmin.created`、`admin.created` |
| `*` | 任意事件 | 无 |
| `[]` (空数组) | 任意事件 | 无 |

## 默认数据

启动后内存中已有一个示例订阅、一条已投递的事件,便于直接验证:

| 类型 | 字段 | 值 |
| --- | --- | --- |
| Endpoint | url / event_types | `https://example.com/webhook` / `["user.*"]` |
| Event | type | `user.created` |
| Delivery | status / attempts | `success` / `1` |

## 本地运行

本机需要 Go 1.22 或更高版本。项目只用标准库,因此不需要 `go mod download`。

运行测试:

```bash
go test ./...
```

启动服务:

```bash
go run .
```

默认监听 `0.0.0.0:8795`,可以通过 `PORT` 覆盖:

```bash
PORT=18795 go run .
```

## 请求示例

健康检查:

```bash
curl http://127.0.0.1:8795/health
```

注册一个只订阅 `order.*` 的订阅者:

```bash
curl -X POST http://127.0.0.1:8795/endpoints \
  -H 'content-type: application/json' \
  -d '{"url":"https://example.com/order-hook","event_types":["order.*"]}'
```

投递一条事件(会同步扇出到所有匹配的订阅):

```bash
curl -X POST http://127.0.0.1:8795/events \
  -H 'content-type: application/json' \
  -d '{"type":"order.paid","payload":{"order_id":"o-1","amount":99}}'
```

预期响应:

```json
{
  "event": {"id":"...","type":"order.paid","...":"..."},
  "deliveries": [{"id":"...","endpoint_id":"...","status":"...","attempts":1,"...":"..."}]
}
```

只看失败的投递:

```bash
curl 'http://127.0.0.1:8795/deliveries?status=failed'
```

## 关键文件

- `main.go`:入口,从 `PORT` 环境变量读端口(默认 8795)
- `webhook/store.go`:`Endpoint` / `Event` / `Delivery` 模型,`Store` 内存存储,事件类型 / URL 校验,`DefaultStore` 提供 1 条样例
- `webhook/dispatcher.go`:`Sign` HMAC 签名、`Fanout` 扇出、`Retry` 重投、`BackoffFor` 指数退避
- `webhook/server.go`:HTTP 路由,基于 `http.ServeMux`,`/endpoints/`、`/events/`、`/deliveries/` 前缀路由
- `webhook/store_test.go`:模型校验、订阅匹配、投递列表过滤
- `webhook/dispatcher_test.go`:HMAC 一致性、退避表、扇出 / 重试 / 死信路径
- `webhook/server_test.go`:HTTP 端到端,含失败 / 重试 / 状态过滤

## Docker 环境

确保 Docker Desktop 已启动。

构建镜像:

```bash
docker build -t webhook-fanout-go .
```

启动 HTTP 服务:

```bash
docker run --rm -p 8795:8795 webhook-fanout-go
```

服务启动后,在另一个终端验证健康检查:

```bash
curl http://127.0.0.1:8795/health
```

预期响应:

```json
{"ok":true}
```

运行容器内测试:

```bash
docker run --rm webhook-fanout-go go test ./...
```

验证容器工作目录:

```bash
docker run --rm webhook-fanout-go pwd
```

预期输出 `/app`。

验证容器内初始 Git 工作区:

```bash
docker run --rm webhook-fanout-go git status --short
```

预期没有任何输出,表示容器内 `/app` 是干净的初始仓库。

## 常见问题

### 投递失败后多久会重试?

`webhook/dispatcher.go` 里的 `BackoffFor(attempts)` 给出等待时长:第 1 次失败后等 1 秒、第 2 次 2 秒、第 3 次 4 秒……每次翻倍,封顶 5 分钟。当前服务**不会主动**到点重试,需要由调用方观察 `next_retry_at` 后调 `POST /deliveries/{id}/retry`。

### 失败 5 次后呢?

`Attempts >= MaxAttempts (5)` 时 `status` 翻成 `dead`,`next_retry_at` 被清空。`POST /deliveries/{id}/retry` 会被拒绝(`code: "delivery_dead"`),需要人为介入(例如先 PATCH 修复 endpoint URL,再造一条新 event)。

### 怎么验证 webhook 签名?

订阅端用同样的 secret 算 `hmac_sha256(secret, raw_body)`,十六进制编码后与 `X-Webhook-Signature: sha256=<hex>` 的尾部比较,常用 `crypto.timingSafeEqual` / `hmac.equal`。

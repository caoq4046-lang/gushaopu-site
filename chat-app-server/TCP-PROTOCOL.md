# 聊天 App TCP 协议（v1）

传输：TCP + TLS 1.2+（ALPN = `chat-tcp/1`）。服务端地址 `sg-sgp06.altare.global:26100`，自签证书，客户端 TOFU 指纹锁定（首次连接保存 SHA-256 指纹，变更则阻断并提示）。
沙盒一/沙盒二均为 TCP+TLS：沙盒一连 `sg-sgp06.altare.global:26100`；沙盒二连 `realistic-fps.go.altare.global:26100`（同端口，DNS 不同入口；不可达时界面显示不可达，用户切回沙盒一）。

## 帧格式

每帧：`[4B 大端总长][4B 大端头长][JSON 头][原始载荷]`，总长 = 4 + 头长 + 载荷长（不含总长字段本身）。单帧上限 40MB。

- 请求帧（客户端→服务端）头：`{"id":123,"method":"POST","path":"/api/login","token":"...","content_type":"application/json"}`，载荷 = 请求体原始字节（JSON 或 multipart 原样）。语义与原 HTTP API 完全一致（路径、字段、状态码、响应体不变），服务端内部转发到同一套业务逻辑。
- 响应帧（服务端→客户端）头：`{"id":123,"status":200,"content_type":"application/json"}`，载荷 = 响应体原始字节。
- 推送帧（服务端→客户端）头：`{"push":true}`，载荷 = 与原 WS 相同的 JSON（如 `{"t":"message","message":{...}}`）。
- 客户端控制帧：沿用原 WS 语义，头 `{"ctl":true}`，载荷 JSON：`{"t":"send",...}`（也可直接用请求帧发消息，二选一，推荐请求帧）、`{"t":"read","chat_id":"..."}`、`{"t":"ping"}`。
- 心跳：客户端每 20 秒发 `{"t":"ping"}` 控制帧；服务端回 `{"t":"pong"}` 推送帧。任一方向 75 秒无数据视为断线，客户端指数退避重连（1s→60s）并在重连后重新拉取聊天列表补齐。

## 连接流程

1. TCP 连接 → TLS 握手（ALPN `chat-tcp/1`，校验/锁定证书指纹）。
2. 登录前可直接发请求帧（注册/登录/测速）；登录成功拿到 token 后，后续请求帧头带 `token`，同时发控制帧 `{"t":"auth","token":"..."}` 注册推送（服务端据此把该连接加入推送 hub；token 失效时服务端回推送帧 `{"t":"auth_expired"}` 并关闭连接）。
3. 测速：发请求帧 `GET /health` 计时（连接已建立时测往返；选线路页测速包含建连+TLS+往返）。

## 兼容说明

服务端同时保留 HTTP API（网页端/后台/探活），App 不再使用 HTTP。明文 TCP 不接受业务帧（必须 TLS）。

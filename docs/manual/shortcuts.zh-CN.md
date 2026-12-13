# 用快捷指令触发备份

[English](shortcuts.md) · [返回手册](../OPERATIONS.zh-CN.md)

带令牌的触发链接可以让 iPhone 的「快捷指令」、Siri 或「操作按钮」通过 `POST` 开始备份、通过 `GET` 查询进度，无需打开控制台、无需管理员密码，也不在手机端保存登录会话。

## 作用域与安全边界

- **仅限窄权限操作**：令牌只能**开始一次备份**（`POST /hooks/backup`）和**读取备份状态**（`GET /hooks/status`）。停止、删除、恢复、解包和修改配置仍然必须登录管理员后台操作。
- **不解除自动备份暂缓**：快捷指令触发的任务在任务历史中标记为 `source: "shortcut"`（快捷指令备份），**不会**解除管理员手动停止备份后设置的自动备份暂缓状态。
- **实例级共享令牌与 SHA-1 设备 ID**：同一实例上所有设备的触发链接共用**同一枚令牌**（以 `hook.backup_token.v1` 保存在加密的 `secrets.enc` 中），并通过设备 UDID 的小写 SHA-1 摘要（`<device_id>`）区分目标手机，不在链接、二维码或 `/hooks/*` 响应中暴露原始硬件 UDID。拿到令牌即可读取全实例设备状态并触发任意设备，请妥善保管。

## 生成触发链接

1. 登录后打开右上角菜单，选择 **快捷指令**（也可以直接访问 `/shortcuts`）。
2. 点击 **生成触发链接**。页面会按「每台手机一条」的方式列出设备对应的 SHA-1 设备 ID 与链接，例如 `http://<主机>:9000/hooks/backup/<device_id>?token=<令牌>`，每条都带复制按钮和离线内联 SVG 二维码。
3. 如果你通过本机回环地址（`localhost` / `127.0.0.1`）访问控制台，在 iPhone 使用前请将主机名改为服务器的局域网地址。

令牌保存在加密的密钥库（`secrets.enc`）中，重启后依然有效。实例没有可用密钥库时，页面会提示 **密钥库不可用**，入口保持关闭（返回 `404`）。

## 每台设备的链接与二维码

设备的 SHA-1 设备 ID 写在路径里（`/hooks/backup/<device_id>`），因此**不需要再传 `device` 参数**，也不暴露原始硬件 UDID，每台手机对应一条固定链接：

```
http://<主机>:9000/hooks/backup/<device_id>?token=<令牌>
http://<主机>:9000/hooks/status/<device_id>?token=<令牌>
```

- **用 iPhone 相机扫码** 会在 Safari 中打开一个轻量确认页（`GET /hooks/backup/<device_id>?token=<令牌>`）。打开或刷新页面都不会自动开始备份，点按页面上的 **开始备份** 按钮后才发送 `POST` 请求并可查看进度；这样可以避免聊天软件链接预览、Safari 预取或误扫直接启动备份。
- 注意在 Safari 打开带 `?token=` 的链接仍会在浏览器访问一次该地址；日常自动化建议优先配置为 `POST` 快捷指令（若经过反向代理，优先改用 `Authorization: Bearer` 请求头）。
- 当完整链接超过离线二维码 213 字节容量上限（例如域名很长）时，页面会隐藏二维码并提示直接复制链接。

## 配置快捷指令

1. 打开「快捷指令」，新建一个快捷指令，添加操作 **获取 URL 内容**。
2. 粘贴对应手机的触发链接，将 **方法** 从 `GET` 改为 **`POST`**，不需要请求体。
3. 如果前端有会记录查询串的反向代理，可去掉 URL 里的 `?token=`，改为添加请求头 `Authorization: Bearer <令牌>` 或 `X-IOSBK-Hook-Token: <令牌>`。
4. 可再加一个 **显示通知**，插入返回的 `message` 字段（或加 `format=text` 直接输出纯文本），在锁屏上即可看到结果。

同一个快捷指令可以放到 **桌面** 当按钮、绑定 **Siri** 语句、挂到 **操作按钮**，也可以做成自动化，例如「连接到 Wi-Fi 时」「接入电源时」。

## 请求参数

| 参数 | 作用 |
|---|---|
| `device` | 可选。目标设备：完整 SHA-1 设备 ID、唯一设备名，或 4 位以上的唯一 SHA-1 前缀。链接已形如 `/hooks/backup/<device_id>` 或 `/hooks/status/<device_id>` 时无需再传；同时存在时路径始终优先。 |
| `mode` | `auto`（默认，自动选择备份模式：有兼容基线时走增量，否则走全量）或 `full`（强制执行全量本地备份）。 |
| `format` | `format=text` 返回一行纯文本而非 JSON（触发、状态查询与错误响应均适用），方便直接用于通知。 |

路径里的设备名支持 URL 编码，名称含空格或斜杠也能正常匹配。若出现重名设备或命中多台的 SHA-1 前缀，一律返回 `409` 及候选列表，不会静默挑第一台。`/hooks/*` 不接受也不返回原始硬件 UDID。

令牌有三种携带方式，按顺序匹配：`Authorization: Bearer <令牌>`、`X-IOSBK-Hook-Token` 请求头、`token` 查询参数。

## 触发返回结果（`POST /hooks/backup`）

成功触发返回 `202`：

```json
{
  "ok": true,
  "state": "started",
  "source": "shortcut",
  "message": "备份已开始。",
  "device": {"device_id": "<device_id>", "name": "iPhone", "online": true, "connection": "usb"},
  "backup_job_id": "bkp-…",
  "requested_mode": "auto",
  "status_url": "http://<主机>:9000/hooks/status/<device_id>?token=<令牌>"
}
```

`status_url` 指向同一台手机。若触发请求使用的是请求头鉴权（`Authorization: Bearer` 或 `X-IOSBK-Hook-Token`），`status_url` 不会回显 `?token=`，避免把凭据重新写回查询日志。

| 状态码 | `message_code` / `error_code` | 含义 |
|---|---|---|
| `404` | `api.hook_not_configured` | 还没生成触发链接，或密钥库不可用 |
| `401` | `api.hook_token_required` / `api.hook_token_invalid` | 缺少令牌或令牌错误 |
| `405` | `api.hook_post_required` | 非浏览器客户端对 `/hooks/backup` 发起了 `GET`（请把快捷指令方法改为 `POST`） |
| `429` | `api.hook_rate_limited` | 同一来源地址一分钟内无效尝试超过 10 次（附带 `Retry-After`；携带有效令牌的请求不会因共享反向代理上的无效请求而被锁死） |
| `400` | `api.invalid_backup_mode` | `mode` 不是 `auto` 或 `full` |
| `409` | `api.hook_device_offline` | 未指定设备且当前没有在线设备 |
| `409` | `api.hook_device_ambiguous` / `api.hook_device_query_ambiguous` | 多台设备在线（未指定目标）或名称/前缀匹配到多台设备；响应会返回候选列表 |
| `409` | `api.hook_device_missing` | 路径或 `device` 没有匹配到任何设备 |
| `409` | `error_code: offline` / `not_charging` / `low_battery` / `busy` / `connection_unavailable` / `removed` / `removal_pending` | 与控制台「立即备份」相同的准入条件（包含调度检查占用），同时给出 `battery`、`min_battery` |
| `409` | `api.backup_busy`（`error_code: backup_busy`） | 备份并发槽已满 |

设备上「仅充电时备份」「最低电量」等规则依然生效，快捷指令不能绕过它们。

## 查询进度（`GET /hooks/status`）

`GET /hooks/status/<device_id>` 返回该台设备的状态（`backup_in_progress` 仅统计本次返回范围内的活跃备份任务，不会把解包或校验等其他操作算作备份中）：

```json
{
  "ok": true,
  "backup_in_progress": 1,
  "message": "iPhone：正在备份（42.5%）。",
  "device": {
    "device_id": "<device_id>",
    "name": "iPhone",
    "online": true,
    "connection": "usb",
    "backing_up": true,
    "state": "running",
    "active_operation": "backup",
    "progress": {"state": "running", "phase": "receiving", "percent": 42.5}
  }
}
```

去掉路径里的设备（`/hooks/status`）则返回全部设备，适合做「播报所有手机状态」的快捷指令。加上 `format=text` 可直接取得本地化单行 `message`。失败信息通过稳定的 `last_backup_error_code` 和 `last_backup_message_code` 返回，不暴露宿主机原始路径诊断。

## 命令行等价写法

```sh
curl -s -X POST -H "Authorization: Bearer <令牌>" "http://<主机>:9000/hooks/backup/<device_id>"
curl -s -H "Authorization: Bearer <令牌>" "http://<主机>:9000/hooks/status/<device_id>"
```

## 重新生成与停用

- **重新生成** 会立刻签发新令牌，所有旧链接与二维码立即失效，记得同步更新快捷指令。
- **停用** 会删除令牌，所有 `/hooks/*` 路由都会返回 `404`，直到再次生成。

这两个动作都需要登录会话与 CSRF 请求头，因此快捷指令本身无法轮换自己的凭据。

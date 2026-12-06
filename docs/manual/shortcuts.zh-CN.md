# 用快捷指令触发备份

[English](shortcuts.md) · [返回手册](../OPERATIONS.zh-CN.md)

一条链接就能开始备份并查询进度，因此在 iPhone 的「快捷指令」、Siri 或「操作按钮」里都不需要打开后台、也不需要管理员密码。链接本身带着一枚长随机令牌，手机端不保存任何会话。

这个入口只做两件事：开始备份、读取状态。停止、删除、恢复、解包和修改配置仍然必须登录后台操作。

## 生成触发链接

1. 登录后打开右上角菜单，选择 **快捷指令**（也可以直接访问 `/shortcuts`）。
2. 点击 **生成触发链接**。页面会按「每台手机一条」的方式列出链接，例如 `http://<主机>:9000/hooks/backup/<udid>?token=<令牌>`，每条都带复制按钮和二维码。
3. 像对待密码一样保管这些链接：任何拿到链接的人都能触发备份。

令牌保存在加密的密钥库（`secrets.enc`）里，因此重启后依然有效，页面也始终能显示完整链接。实例没有可用密钥库时，页面会提示 **密钥库不可用**，入口保持关闭（返回 `404`）。

## 链接已经绑定设备

设备写在路径里（`/hooks/backup/<udid>`），所以**不需要再传 `device` 参数**，快捷指令里就是一条固定链接：

```
http://<主机>:9000/hooks/backup/00008140-000424382680801C?token=<令牌>
http://<主机>:9000/hooks/status/00008140-000424382680801C?token=<令牌>
```

- 页面上每台手机一个区块，左边是链接、右边是二维码，扫码即触发一次备份（用相机扫，Safari 会打开这条链接）。
- 换成另一台手机时，用另一台自己的链接，不会误备份别人。
- 只有一台设备在线、且想共用一条链接时，仍可使用不带设备的 `/hooks/backup?token=<令牌>`，详见下面的参数表。

## 配置快捷指令

1. 打开「快捷指令」，新建一个快捷指令，添加操作 **获取 URL 内容**。
2. 粘贴该台手机的链接，方法保持 `GET`，不需要请求体、请求头，也不需要身份验证。
3. 可再加一个 **显示通知**，把返回内容（`message` 或 `device.name`）插进去，这样在锁屏上也能看到结果。

同一个快捷指令可以放到 **桌面** 当按钮、绑定 **Siri** 语句、挂到 **操作按钮**，也可以做成自动化，例如「连接到 Wi-Fi 时」「接入电源时」。

## 请求参数

| 参数 | 作用 |
|---|---|
| `device` | 可选。目标设备：完整 UDID、设备名，或 4 位以上的 UDID 前缀。链接形如 `/hooks/backup/<udid>` 时不需要；只在多条设备共用一条通用链接时才用。 |
| `mode` | `auto`（默认，增量备份）或 `full`（重建整份本地备份）。 |
| `format` | `format=text` 返回一行纯文本而不是 JSON，方便直接用于通知。 |

路径里的设备名会做 URL 编码，名称中含空格或斜杠也能正常使用。

令牌有三种携带方式，按顺序匹配：`Authorization: Bearer <令牌>`、`X-IOSBK-Hook-Token` 请求头、`token` 查询参数。如果前面有反向代理或 CDN 会记录访问日志里的查询串，优先用请求头写法。

## 返回结果

成功触发返回 `202`：

```json
{
  "ok": true,
  "state": "started",
  "message": "备份已开始。",
  "device": {"udid": "00008140-…", "name": "iPhone", "online": true, "connection": "USB"},
  "backup_job_id": "bkp-…",
  "requested_mode": "auto",
  "status_url": "http://<主机>:9000/hooks/status/00008140-…?token=<令牌>"
}
```

`status_url` 已经带着同一台设备，快捷指令可以直接接着查进度。

| 状态码 | `message_code` / `error_code` | 含义 |
|---|---|---|
| `404` | `api.hook_not_configured` | 还没生成触发链接，或密钥库不可用 |
| `401` | `api.hook_token_required` / `api.hook_token_invalid` | 缺少令牌或令牌错误 |
| `429` | `api.hook_rate_limited` | 同一来源一分钟内失败超过 10 次，稍后重试 |
| `409` | `api.hook_device_offline` | 没有在线设备，且请求没有指定设备 |
| `409` | `api.hook_device_ambiguous` | 多台设备在线；响应会列出候选，请改用带设备的链接 |
| `409` | `api.hook_device_missing` | 路径或 `device` 没有匹配到任何设备 |
| `409` | `error_code: offline` / `not_charging` / `low_battery` / `busy` | 与页面「立即备份」相同的准入条件，同时给出 `battery`、`min_battery` |
| `409` | `api.backup_busy` | 备份并发已满 |

设备上「仅充电时备份」「最低电量」等规则依然生效，快捷指令不能绕过它们。如果希望快捷指令总能触发，请先在控制台调整该设备的规则。

## 查询进度

`GET /hooks/status/<udid>?token=<令牌>` 只返回那台设备的状态：

```json
{
  "ok": true,
  "backup_in_progress": 1,
  "device": {
    "udid": "00008140-…",
    "name": "iPhone",
    "online": true,
    "connection": "USB",
    "backing_up": true,
    "state": "running",
    "progress": {"state": "receiving", "phase": "receiving", "percent": 42.5}
  }
}
```

去掉路径里的设备（`/hooks/status?token=<令牌>`）则返回全部设备，适合做「播报所有手机状态」的快捷指令。

## 命令行等价写法

```sh
curl -s "http://<主机>:9000/hooks/backup/<udid>?token=<令牌>"
curl -s -H "Authorization: Bearer <令牌>" "http://<主机>:9000/hooks/status/<udid>"
```

## 重新生成与停用

- **重新生成** 会立刻签发新令牌，所有旧链接（含二维码）立即失效，记得同步更新快捷指令。
- **停用** 会删除令牌，两条 `/hooks/*` 路由都会返回 `404`，直到再次生成。

这两个动作都需要登录会话与 CSRF 请求头，因此快捷指令本身无法轮换自己的凭据。

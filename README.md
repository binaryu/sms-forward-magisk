# SMS & Call Forwarder

中文 | [English](docs/README_EN.md)

基于 Go 的原生 Magisk / KernelSU / APatch 模块，通过 `inotify` 监听短信和通话数据库，无新记录时进程休眠，无外部依赖。

## 功能

- 监听短信及未接/拒接来电（支持联系人姓名、通话时长与双卡槽识别）
- 只读打开数据库（`mode=ro`），不修改系统未读状态
- 状态写入 `/data/adb/sms_tg_forwarder/state.json`（兼容读取旧版 `last_msg.txt` / `last_call.txt`）
- 积压与限流保护：按 `MAX_AGE_MINUTES` 跳过超时旧记录，超过 `BATCH_THRESHOLD` 条时合并为一条摘要，连续发送按 `SEND_INTERVAL_MS` 间隔，并处理推送通道的 HTTP `429 Retry-After` 退避
- 适配 Magisk、KernelSU、APatch，支持模块 Action 按钮查看状态与日志；启动前日志超过 2MB 自动截断保留末尾 1000 行
- 推送通道（可多开）：Bark、企业微信群机器人、Telegram Bot、通用 Webhook、Apprise API

## 安装

从 [Releases](https://github.com/binaryu/sms-forward-magisk/releases) 下载 `sms_tg_forwarder-arm64.zip`，在 Magisk / KernelSU / APatch 管理器中刷入并重启。

## 配置

编辑 `/data/adb/modules/sms_tg_forwarder/config.env`，保存后守护进程自动热重载。完整参数见 [config.env.example](sms_tg_forwarder/config.env.example)。

### 推送通道

```sh
# Bark
BARK_KEY=your_bark_key
BARK_GROUP=短信转发

# 企业微信群机器人
WECHAT_WEBHOOK=https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxxx-xxxx

# Telegram Bot（可选 PROXY_URL）
TELEGRAM_BOT_TOKEN=123456:ABC-DEF
TELEGRAM_CHAT_ID=123456789
PROXY_URL=http://127.0.0.1:7890

# 通用 Webhook（POST / GET / PUT，支持 {{type}} {{from}} {{body}} {{time}}）
WEBHOOK_URL=https://oapi.dingtalk.com/robot/send?access_token=xxxx
WEBHOOK_METHOD=POST
WEBHOOK_BODY={"msgtype":"text","text":{"content":"【{{type}}】来自: {{from}}\n内容: {{body}}\n时间: {{time}}"}}

# Apprise API
APPRISE_URL=http://192.168.1.100:8000/notify/sms
```

### 积压与限流

```sh
STATE_FILE=/data/adb/sms_tg_forwarder/state.json
MAX_AGE_MINUTES=30     # 超过此时长的历史记录直接跳过并推进游标，设 0 关闭
BATCH_THRESHOLD=3      # 单次新记录超过该数量时合并为一条摘要
SEND_INTERVAL_MS=1200  # 逐条发送间隔（毫秒）
```

## 调试

- 在管理器中点击模块 **Action** 查看运行状态、通道配置、游标和最近日志
- 测试短信：`su -c 'touch /data/adb/sms_tg_forwarder/test'`
- 测试来电：`su -c 'touch /data/adb/sms_tg_forwarder/test_call'`
- 查看日志：`su -c 'tail -f /data/adb/sms_tg_forwarder/daemon.log'`

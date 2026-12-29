# SMS & Call Forwarder

[中文](../README.md) | English

A native Go module for Magisk, KernelSU, and APatch. It watches Android SMS and call log databases with `inotify`, sleeps when idle, and has no external dependencies.

## Features

- Forwards inbound SMS and missed/rejected calls (with contact name, duration, and dual-SIM slot detection)
- Opens databases read-only (`mode=ro`) without changing unread status
- Stores dual cursors in `/data/adb/sms_tg_forwarder/state.json` (backward-compatible with legacy `last_msg.txt` / `last_call.txt`)
- Backlog and rate-limit protection: skips records older than `MAX_AGE_MINUTES`, batches bursts above `BATCH_THRESHOLD` into one summary, spaces sends by `SEND_INTERVAL_MS`, and honors HTTP `429 Retry-After`
- Supports Magisk, KernelSU, and APatch, with an Action button for status/logs; rotates `daemon.log` on startup when over 2 MB
- Channels (combinable): Bark, WeChat Work, Telegram Bot, generic Webhook, Apprise API

## Installation

Download `sms_tg_forwarder-arm64.zip` from [Releases](https://github.com/binaryu/sms-forward-magisk/releases), flash it in Magisk / KernelSU / APatch, and reboot.

## Configuration

Edit `/data/adb/modules/sms_tg_forwarder/config.env`. Changes are hot-reloaded. See [config.env.example](../sms_tg_forwarder/config.env.example) for all options.

### Channels

```sh
# Bark
BARK_KEY=your_bark_key
BARK_GROUP=SMS_Forwarder

# WeChat Work
WECHAT_WEBHOOK=https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxxx-xxxx

# Telegram Bot (optional PROXY_URL)
TELEGRAM_BOT_TOKEN=123456:ABC-DEF
TELEGRAM_CHAT_ID=123456789
PROXY_URL=http://127.0.0.1:7890

# Generic Webhook (POST / GET / PUT; placeholders: {{type}} {{from}} {{body}} {{time}})
WEBHOOK_URL=https://oapi.dingtalk.com/robot/send?access_token=xxxx
WEBHOOK_METHOD=POST
WEBHOOK_BODY={"msgtype":"text","text":{"content":"[{{type}}] From: {{from}}\n{{body}}\n{{time}}"}}

# Apprise API
APPRISE_URL=http://192.168.1.100:8000/notify/sms
```

### Backlog & Rate Limit

```sh
STATE_FILE=/data/adb/sms_tg_forwarder/state.json
MAX_AGE_MINUTES=30     # Skip backlog older than this (0 disables)
BATCH_THRESHOLD=3      # Merge into a single summary when exceeding this count
SEND_INTERVAL_MS=1200  # Delay between consecutive sends (ms)
```

## Troubleshooting

- Tap the module **Action** button in the manager for runtime status, active channels, cursors, and recent logs
- Test SMS: `su -c 'touch /data/adb/sms_tg_forwarder/test'`
- Test call: `su -c 'touch /data/adb/sms_tg_forwarder/test_call'`
- Follow logs: `su -c 'tail -f /data/adb/sms_tg_forwarder/daemon.log'`

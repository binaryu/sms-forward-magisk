#!/system/bin/sh

MODDIR=${0%/*}
[ -z "$MODDIR" ] || [ "$MODDIR" = "." ] && MODDIR="/data/adb/modules/sms_tg_forwarder"

DATA_DIR=/data/adb/sms_tg_forwarder
CONFIG_FILE="$MODDIR/config.env"
[ ! -f "$CONFIG_FILE" ] && [ -f "$DATA_DIR/config.env" ] && CONFIG_FILE="$DATA_DIR/config.env"
LOG_FILE="$MODDIR/daemon.log"
PID_FILE="$DATA_DIR/daemon.pid"
BINARY="$MODDIR/system/bin/sms-tg-forwarder"

mkdir -p "$DATA_DIR" "$MODDIR"
touch "$LOG_FILE"
ln -sf "$LOG_FILE" "$DATA_DIR/daemon.log" 2>/dev/null

# 日志防爆盘：启动前超过 2MB 自动保留末尾 1000 行
LOG_SIZE=$(wc -c < "$LOG_FILE" 2>/dev/null || echo 0)
if [ "$LOG_SIZE" -gt 2097152 ] 2>/dev/null; then
  tail -n 1000 "$LOG_FILE" > "${LOG_FILE}.tmp" 2>/dev/null && mv -f "${LOG_FILE}.tmp" "$LOG_FILE"
fi

log() { echo "$(date '+%Y-%m-%d %H:%M:%S') [service.sh] $*" >> "$LOG_FILE"; }

# KernelSU 无挂载模块时兜底软链接
[ "$KSU" = "true" ] && [ -d "/data/adb/ksu/bin" ] && ln -sf "$BINARY" "/data/adb/ksu/bin/sms-tg-forwarder" 2>/dev/null

export PATH="/data/adb/ksu/bin:/data/adb/ap/bin:/data/adb/magisk:/system/bin:/system/xbin:$PATH"

# 等待开机与用户解密存储
while [ "$(getprop sys.boot_completed 2>/dev/null)" != "1" ]; do
  sleep 2
done
while [ "$(getprop sys.user.0.ce_available 2>/dev/null)" != "true" ]; do
  [ -d "/data/data/com.android.providers.telephony/databases" ] && break
  [ -d "/data/user/0/com.android.providers.telephony/databases" ] && break
  [ -d "/data/data/com.android.providers.contacts/databases" ] && break
  sleep 2
done

# 初始化配置模板与权限
if [ ! -f "$CONFIG_FILE" ] && [ -f "$MODDIR/config.env.example" ]; then
  cp "$MODDIR/config.env.example" "$CONFIG_FILE"
  log "Generated config.env from template"
fi
chmod 755 "$BINARY" 2>/dev/null
chmod 600 "$CONFIG_FILE" 2>/dev/null

# 防陈旧 PID 碰撞：必须同时匹配进程命令行
if [ -f "$PID_FILE" ]; then
  OLD_PID=$(cat "$PID_FILE" 2>/dev/null)
  if [ -n "$OLD_PID" ] && kill -0 "$OLD_PID" 2>/dev/null && grep -q "sms-tg-forwarder" "/proc/$OLD_PID/cmdline" 2>/dev/null; then
    log "Daemon already running (PID: $OLD_PID)"
    exit 0
  fi
fi

cd "$DATA_DIR" || cd "$MODDIR" || exit 1
TZ_PROP=$(getprop persist.sys.timezone 2>/dev/null)
export TZ="${TZ_PROP:-Asia/Shanghai}"
export CONFIG_FILE

# 配置解析、校验、重试与限流全部交给 Go 二进制本身
log "Launching daemon: $BINARY"
"$BINARY" >> "$LOG_FILE" 2>&1 &
NEW_PID="$!"
echo "$NEW_PID" > "$PID_FILE"
log "Daemon started (PID: $NEW_PID)"

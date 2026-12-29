package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/fsnotify/fsnotify"
	_ "modernc.org/sqlite"
)

const (
	defaultDBPath1         = "/data/data/com.android.providers.telephony/databases/mmssms.db"
	defaultDBPath2         = "/data/user/0/com.android.providers.telephony/databases/mmssms.db"
	defaultDBPath3         = "/data/user_de/0/com.android.providers.telephony/databases/mmssms.db"
	defaultLastMsgPath     = "./last_msg.txt"
	defaultLastCallPath    = "./last_call.txt"
	defaultStatePath       = "./state.json"
	defaultMaxAgeMinutes   = 30
	defaultBatchThreshold  = 3
	defaultSendIntervalMs  = 1200
	defaultCACertDir       = "/system/etc/security/cacerts"
	debounceDelay          = 800 * time.Millisecond
)

type forwarderState struct {
	SMSID  int64 `json:"sms_id"`
	SMSTs  int64 `json:"sms_ts"`
	CallID int64 `json:"call_id"`
	CallTs int64 `json:"call_ts"`
}

type retryAfterError struct {
	Delay time.Duration
	Err   error
}

func (e *retryAfterError) Error() string { return e.Err.Error() }
func (e *retryAfterError) Unwrap() error { return e.Err }

func parseHTTPStatusError(name string, resp *http.Response) error {
	responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	baseErr := fmt.Errorf("%s returned %s: %s", name, resp.Status, strings.TrimSpace(string(responseBody)))
	if resp.StatusCode == http.StatusTooManyRequests {
		delay := 5 * time.Second
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				delay = time.Duration(secs) * time.Second
			} else if t, err := http.ParseTime(ra); err == nil {
				if d := time.Until(t); d > 0 {
					delay = d
				}
			}
		}
		if delay > 60*time.Second {
			delay = 60 * time.Second
		}
		return &retryAfterError{Delay: delay, Err: baseErr}
	}
	return baseErr
}

func loadState(path string) forwarderState {
	var st forwarderState
	data, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	_ = json.Unmarshal(data, &st)
	return st
}

func saveState(path string, st forwarderState) error {
	if path == "" {
		return nil
	}
	tmp := path + ".tmp"
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type config struct {
	DBPath           string
	LastMsgPath      string
	DNSServer        string
	ProxyURL         string
	TelegramBotToken string
	TelegramChatID   string
	AppriseURL       string
	AppriseURLs      string
	AppriseTitle     string
	AppriseType      string
	AppriseFormat    string
	AppriseUseProxy  bool
	WebhookURL       string
	WebhookMethod    string
	WebhookHeaders   string
	WebhookBody      string
	WebhookUseProxy  bool

	// Bark 配置
	BarkKey      string
	BarkServer   string
	BarkGroup    string
	BarkSound    string
	BarkIcon     string
	BarkUseProxy bool

	// 企业微信群机器人配置
	WechatWebhook  string
	WechatUseProxy bool

	// 通话记录配置
	EnableCallForward bool
	CallDBPath        string
	CallForwardTypes  string
	LastCallPath      string

	// 防积压与 429 限流保护
	StateFile      string
	MaxAge         time.Duration
	BatchThreshold int
	SendInterval   time.Duration

	CACertFile  string
	CACertDir   string
	TLSInsecure bool
}

type smsRecord struct {
	ID      int64
	Address string
	Body    string
	Type    string    // "sms" (默认) 或 "call"
	SimInfo string    // 例如: "卡1 (15374773057)" 或 "卡2"
	Time    time.Time // 事件时间
}

type Sender interface {
	SendSMS(ctx context.Context, record smsRecord) error
}

type multiSender struct {
	senders []Sender
}

func (m *multiSender) SendSMS(ctx context.Context, record smsRecord) error {
	var errs []error
	for _, s := range m.senders {
		if err := s.SendSMS(ctx, record); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type telegramSender struct {
	apiURL string
	chatID string
	client *http.Client
}

func (s *telegramSender) SendSMS(ctx context.Context, record smsRecord) error {
	msgTime := record.Time
	if msgTime.IsZero() {
		msgTime = time.Now()
	}
	timeStr := msgTime.Format("2006-01-02 15:04:05")

	var text string
	simLine := ""
	if record.SimInfo != "" {
		simLine = fmt.Sprintf("\n卡槽: %s", record.SimInfo)
	}
	if record.Type == "call" {
		text = fmt.Sprintf("📞 【未接来电】\n号码: %s%s\n时间: %s\n详情: %s", record.Address, simLine, timeStr, record.Body)
	} else {
		text = fmt.Sprintf("📩 【收到短信】\n发信人: %s%s\n时间: %s\n内容: %s", record.Address, simLine, timeStr, record.Body)
	}

	payload := map[string]string{
		"chat_id": s.chatID,
		"text":    text,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal telegram payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create telegram request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("post telegram message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return parseHTTPStatusError("telegram", resp)
	}

	return nil
}

type barkSender struct {
	serverURL string
	deviceKey string
	group     string
	sound     string
	icon      string
	client    *http.Client
}

type barkPayload struct {
	DeviceKey string `json:"device_key,omitempty"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	Group     string `json:"group,omitempty"`
	Sound     string `json:"sound,omitempty"`
	Icon      string `json:"icon,omitempty"`
	Level     string `json:"level,omitempty"`
}

func (s *barkSender) SendSMS(ctx context.Context, record smsRecord) error {
	msgTime := record.Time
	if msgTime.IsZero() {
		msgTime = time.Now()
	}
	timeStr := msgTime.Format("2006-01-02 15:04:05")

	var title, body, group string
	if record.Type == "call" {
		title = fmt.Sprintf("📞 未接来电: %s", record.Address)
		body = fmt.Sprintf("[%s] %s", timeStr, record.Body)
		if record.SimInfo != "" {
			body = fmt.Sprintf("[%s] [%s] %s", record.SimInfo, timeStr, record.Body)
		}
		group = "未接来电"
	} else {
		title = fmt.Sprintf("📩 短信来自: %s", record.Address)
		body = record.Body
		if record.SimInfo != "" {
			body = fmt.Sprintf("[%s]\n%s", record.SimInfo, record.Body)
		}
		group = s.group
		if group == "" {
			group = "短信转发"
		}
	}

	reqURL := strings.TrimRight(s.serverURL, "/") + "/push"
	payload := barkPayload{
		DeviceKey: s.deviceKey,
		Title:     title,
		Body:      body,
		Group:     group,
		Sound:     s.sound,
		Icon:      s.icon,
		Level:     "active",
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal bark payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("create bark request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("post bark message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseHTTPStatusError("bark", resp)
	}

	return nil
}

type wechatSender struct {
	webhookURL string
	client     *http.Client
}

func (s *wechatSender) SendSMS(ctx context.Context, record smsRecord) error {
	msgTime := record.Time
	if msgTime.IsZero() {
		msgTime = time.Now()
	}
	timeStr := msgTime.Format("2006-01-02 15:04:05")

	var content string
	simLine := ""
	if record.SimInfo != "" {
		simLine = fmt.Sprintf("\n接收卡槽：%s", record.SimInfo)
	}
	if record.Type == "call" {
		content = fmt.Sprintf("【未接来电通知】\n来电号码：%s%s\n来电时间：%s\n详情说明：%s", record.Address, simLine, timeStr, record.Body)
	} else {
		content = fmt.Sprintf("【收到短信通知】\n发信号码：%s%s\n收信时间：%s\n短信内容：\n%s", record.Address, simLine, timeStr, record.Body)
	}

	payload := map[string]any{
		"msgtype": "text",
		"text": map[string]any{
			"content": content,
		},
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal wechat payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhookURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("create wechat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("post wechat message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseHTTPStatusError("wechat", resp)
	}

	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if len(bodyBytes) > 0 && json.Unmarshal(bodyBytes, &result) == nil {
		if result.ErrCode != 0 {
			return fmt.Errorf("wechat api error (code %d): %s", result.ErrCode, result.ErrMsg)
		}
	}

	return nil
}

type appriseSender struct {
	apiURL  string
	urls    string
	title   string
	msgType string
	format  string
	client  *http.Client
}

type apprisePayload struct {
	URLs   string `json:"urls,omitempty"`
	Title  string `json:"title,omitempty"`
	Body   string `json:"body"`
	Type   string `json:"type,omitempty"`
	Format string `json:"format,omitempty"`
}

func (s *appriseSender) SendSMS(ctx context.Context, record smsRecord) error {
	msgTime := record.Time
	if msgTime.IsZero() {
		msgTime = time.Now()
	}
	timeStr := msgTime.Format("2006-01-02 15:04:05")

	var title, body string
	simLine := ""
	if record.SimInfo != "" {
		simLine = fmt.Sprintf("\n卡槽: %s", record.SimInfo)
	}
	if record.Type == "call" {
		// 严谨处理通话标题：绝不出现“短信”字眼
		if s.title == "" || strings.Contains(s.title, "短信") {
			title = fmt.Sprintf("📞 未接来电: %s", record.Address)
		} else {
			title = strings.ReplaceAll(s.title, "{{from}}", record.Address)
			title = strings.ReplaceAll(title, "{{FROM}}", record.Address)
			title = strings.ReplaceAll(title, "{{type}}", "未接来电")
			title = strings.ReplaceAll(title, "{{sim}}", record.SimInfo)
		}
		body = fmt.Sprintf("【未接来电】\n来电号码: %s%s\n来电时间: %s\n详情说明: %s", record.Address, simLine, timeStr, record.Body)
	} else {
		if s.title == "" {
			title = fmt.Sprintf("📩 收到来自 %s 的短信", record.Address)
		} else {
			title = strings.ReplaceAll(s.title, "{{from}}", record.Address)
			title = strings.ReplaceAll(title, "{{FROM}}", record.Address)
			title = strings.ReplaceAll(title, "{{type}}", "短信")
			title = strings.ReplaceAll(title, "{{sim}}", record.SimInfo)
		}
		body = fmt.Sprintf("【收到短信】\n发信人: %s%s\n收信时间: %s\n短信内容: %s", record.Address, simLine, timeStr, record.Body)
	}

	payload := apprisePayload{
		URLs:   s.urls,
		Title:  title,
		Body:   body,
		Type:   s.msgType,
		Format: s.format,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal apprise payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiURL, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("create apprise request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("post apprise message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseHTTPStatusError("apprise", resp)
	}

	return nil
}

type webhookSender struct {
	rawURL       string
	method       string
	headers      string
	bodyTemplate string
	client       *http.Client
}

func (s *webhookSender) SendSMS(ctx context.Context, record smsRecord) error {
	msgTime := record.Time
	if msgTime.IsZero() {
		msgTime = time.Now()
	}
	timeStr := msgTime.Format("2006-01-02 15:04:05")
	timestampMs := strconv.FormatInt(msgTime.UnixMilli(), 10)

	typeVal := "短信"
	typeUpper := "SMS"
	if record.Type == "call" {
		typeVal = "未接来电"
		typeUpper = "CALL"
	}

	reqURL := s.rawURL
	reqURL = strings.ReplaceAll(reqURL, "{{type}}", url.QueryEscape(typeVal))
	reqURL = strings.ReplaceAll(reqURL, "{{TYPE}}", url.QueryEscape(typeUpper))
	reqURL = strings.ReplaceAll(reqURL, "[type]", url.QueryEscape(typeVal))
	reqURL = strings.ReplaceAll(reqURL, "{{from}}", url.QueryEscape(record.Address))
	reqURL = strings.ReplaceAll(reqURL, "{{FROM}}", url.QueryEscape(record.Address))
	reqURL = strings.ReplaceAll(reqURL, "[from]", url.QueryEscape(record.Address))
	reqURL = strings.ReplaceAll(reqURL, "{{body}}", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "{{BODY}}", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "{{msg}}", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "{{MSG}}", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "{{content}}", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "{{CONTENT}}", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "[content]", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "[msg]", url.QueryEscape(record.Body))
	reqURL = strings.ReplaceAll(reqURL, "{{timestamp}}", timestampMs)
	reqURL = strings.ReplaceAll(reqURL, "{{time}}", url.QueryEscape(timeStr))
	reqURL = strings.ReplaceAll(reqURL, "{{sim}}", url.QueryEscape(record.SimInfo))

	headerMap := parseHeaders(s.headers)

	var bodyReader io.Reader
	tmpl := strings.TrimSpace(s.bodyTemplate)

	if tmpl == "" {
		if s.method != http.MethodGet {
			defaultPayload := map[string]any{
				"type":      typeVal,
				"from":      record.Address,
				"content":   record.Body,
				"sim":       record.SimInfo,
				"time":      timeStr,
				"timestamp": msgTime.UnixMilli(),
			}
			data, err := json.Marshal(defaultPayload)
			if err != nil {
				return fmt.Errorf("marshal default webhook payload: %w", err)
			}
			bodyReader = bytes.NewReader(data)
			if headerMap.Get("Content-Type") == "" {
				headerMap.Set("Content-Type", "application/json; charset=utf-8")
			}
		}
	} else {
		isJSON := strings.HasPrefix(tmpl, "{") || strings.HasPrefix(tmpl, "[")
		addressVal := record.Address
		bodyVal := record.Body
		if isJSON {
			addressVal = jsonEscape(addressVal)
			bodyVal = jsonEscape(bodyVal)
		}

		bodyStr := tmpl
		bodyStr = strings.ReplaceAll(bodyStr, "{{type}}", typeVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{TYPE}}", typeUpper)
		bodyStr = strings.ReplaceAll(bodyStr, "[type]", typeVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{from}}", addressVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{FROM}}", addressVal)
		bodyStr = strings.ReplaceAll(bodyStr, "[from]", addressVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{body}}", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{BODY}}", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{msg}}", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{MSG}}", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{content}}", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{CONTENT}}", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "[content]", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "[msg]", bodyVal)
		bodyStr = strings.ReplaceAll(bodyStr, "{{timestamp}}", timestampMs)
		bodyStr = strings.ReplaceAll(bodyStr, "{{time}}", timeStr)
		simVal := record.SimInfo
		if isJSON {
			simVal = jsonEscape(simVal)
		}
		bodyStr = strings.ReplaceAll(bodyStr, "{{sim}}", simVal)

		bodyReader = strings.NewReader(bodyStr)

		if headerMap.Get("Content-Type") == "" {
			if isJSON {
				headerMap.Set("Content-Type", "application/json; charset=utf-8")
			} else {
				headerMap.Set("Content-Type", "application/x-www-form-urlencoded")
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, s.method, reqURL, bodyReader)
	if err != nil {
		return fmt.Errorf("create webhook request: %w", err)
	}

	for k, vv := range headerMap {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("post webhook message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseHTTPStatusError("webhook", resp)
	}

	return nil
}

func parseHeaders(headerStr string) http.Header {
	h := make(http.Header)
	scanner := bufio.NewScanner(strings.NewReader(headerStr))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			h.Add(strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]))
		}
	}
	return h
}

func jsonEscape(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return s
	}
	if len(b) >= 2 && b[0] == '"' && b[len(b)-1] == '"' {
		return string(b[1 : len(b)-1])
	}
	return s
}

func loadEnvFile(path string) map[string]string {
	result := make(map[string]string)
	file, err := os.Open(path)
	if err != nil {
		return result
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			val := strings.TrimSpace(parts[1])
			if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
				val = val[1 : len(val)-1]
			}
			result[key] = val
		}
	}
	return result
}

func setupAndroidDNS(customDNS string) {
	var dnsList []string
	if customDNS != "" {
		if !strings.Contains(customDNS, ":") {
			customDNS += ":53"
		}
		dnsList = append(dnsList, customDNS)
	}

	for _, prop := range []string{"net.dns1", "net.dns2", "net.wlan0.dns1", "net.rmnet_data0.dns1"} {
		out, err := exec.Command("getprop", prop).Output()
		if err == nil {
			val := strings.TrimSpace(string(out))
			if val != "" && !strings.HasPrefix(val, "::1") && !strings.HasPrefix(val, "127.0.0.1") {
				if !strings.Contains(val, ":") {
					val += ":53"
				}
				dnsList = append(dnsList, val)
			}
		}
	}

	dnsList = append(dnsList, "223.5.5.5:53", "119.29.29.29:53", "114.114.114.114:53", "8.8.8.8:53", "1.1.1.1:53")
	log.Printf("[INIT] Configured DNS fallback resolvers: %s", dnsList[0])

	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{
				Timeout: 3 * time.Second,
			}
			var lastErr error
			for _, server := range dnsList {
				conn, err := d.DialContext(ctx, "udp", server)
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, fmt.Errorf("all DNS resolvers failed: %w", lastErr)
		},
	}
}

func openSQLiteDB(path string) (*sql.DB, error) {
	canonicalPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		canonicalPath = path
	}
	dsn := fmt.Sprintf("file:%s?mode=ro", canonicalPath)
	return sql.Open("sqlite", dsn)
}

func openSQLiteDBWithRetry(ctx context.Context, path string) (*sql.DB, error) {
	var db *sql.DB
	var err error
	for attempt := 1; attempt <= 30; attempt++ {
		db, err = openSQLiteDB(path)
		if err == nil {
			err = db.PingContext(ctx)
			if err == nil {
				return db, nil
			}
			db.Close()
		}
		log.Printf("[WAIT] Waiting for SQLite database %s to become available (%v)... attempt %d/30", filepath.Base(path), err, attempt)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("open sqlite database %s after retries: %w", path, err)
}

func scanDatabases() {
	log.Printf("[SCAN] Scanning Android directories for SMS/MMS and Call databases...")
	roots := []string{
		"/data/data",
		"/data/user/0",
		"/data/user_de/0",
	}

	packages := []string{
		"telephony",
		"mms",
		"sms",
		"message",
		"messaging",
		"contacts",
		"dialer",
		"calllog",
	}

	foundCount := 0
	for _, root := range roots {
		for _, pkg := range packages {
			pattern := filepath.Join(root, "*"+pkg+"*", "databases", "*.db")
			matches, err := filepath.Glob(pattern)
			if err != nil {
				continue
			}
			for _, dbFile := range matches {
				foundCount++
				db, err := openSQLiteDB(dbFile)
				if err != nil {
					log.Printf("[SCAN] Found: %s (open error: %v)", dbFile, err)
					continue
				}

				rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table' OR type='view'")
				if err != nil {
					db.Close()
					continue
				}
				var tables []string
				for rows.Next() {
					var t string
					if err := rows.Scan(&t); err == nil {
						tables = append(tables, t)
					}
				}
				rows.Close()

				log.Printf("[SCAN] Database: %s -> Tables: %v", dbFile, tables)
				db.Close()
			}
		}
	}
	if foundCount == 0 {
		log.Printf("[SCAN] No matching database files found in standard locations.")
	}
}

func findActiveDatabase(explicitPath string) (string, int64, error) {
	if explicitPath != "" {
		if db, err := openSQLiteDB(explicitPath); err == nil {
			var count int64
			_ = db.QueryRow("SELECT count(*) FROM sms").Scan(&count)
			db.Close()
			if count > 0 {
				return explicitPath, count, nil
			}
			log.Printf("[INIT] Explicit DB_PATH %s has 0 messages. Scanning for active database...", explicitPath)
		}
	}

	roots := []string{
		"/data/data",
		"/data/user/0",
		"/data/user_de/0",
	}
	packages := []string{
		"telephony",
		"mms",
		"sms",
		"messaging",
	}

	var bestPath string
	var maxCount int64 = -1

	for _, root := range roots {
		for _, pkg := range packages {
			pattern := filepath.Join(root, "*"+pkg+"*", "databases", "*.db")
			matches, _ := filepath.Glob(pattern)
			for _, dbFile := range matches {
				db, err := openSQLiteDB(dbFile)
				if err != nil {
					continue
				}
				var count int64
				err = db.QueryRow("SELECT count(*) FROM sms").Scan(&count)
				db.Close()
				if err == nil && count > 0 {
					log.Printf("[INIT] Detected candidate SMS DB: %s (contains %d messages in 'sms' table)", dbFile, count)
					if count > maxCount {
						maxCount = count
						bestPath = dbFile
					}
				}
			}
		}
	}

	if bestPath != "" && maxCount > 0 {
		return bestPath, maxCount, nil
	}

	if explicitPath != "" {
		return explicitPath, 0, nil
	}

	return "/data/data/com.android.providers.telephony/databases/mmssms.db", 0, nil
}

func findActiveCallDatabase(explicitPath string) (string, int64, error) {
	if explicitPath != "" {
		if db, err := openSQLiteDB(explicitPath); err == nil {
			var count int64
			err = db.QueryRow("SELECT count(*) FROM calls").Scan(&count)
			db.Close()
			if err == nil {
				return explicitPath, count, nil
			}
			log.Printf("[CALL INIT] Explicit CALL_DB_PATH %s has no 'calls' table: %v", explicitPath, err)
		}
	}

	candidates := []string{
		"/data/data/com.android.providers.contacts/databases/calllog.db",
		"/data/user/0/com.android.providers.contacts/databases/calllog.db",
		"/data/user_de/0/com.android.providers.contacts/databases/calllog.db",
		"/data/data/com.android.providers.contacts/databases/contacts2.db",
		"/data/user/0/com.android.providers.contacts/databases/contacts2.db",
	}

	for _, path := range candidates {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if db, err := openSQLiteDB(path); err == nil {
			var count int64
			err = db.QueryRow("SELECT count(*) FROM calls").Scan(&count)
			db.Close()
			if err == nil {
				log.Printf("[CALL INIT] Found active call database: %s (total records in 'calls': %d)", path, count)
				return path, count, nil
			}
		}
	}

	roots := []string{
		"/data/data",
		"/data/user/0",
		"/data/user_de/0",
	}
	packages := []string{
		"contacts",
		"dialer",
		"calllog",
		"phone",
	}

	for _, root := range roots {
		for _, pkg := range packages {
			pattern := filepath.Join(root, "*"+pkg+"*", "databases", "*.db")
			matches, _ := filepath.Glob(pattern)
			for _, dbFile := range matches {
				if db, err := openSQLiteDB(dbFile); err == nil {
					var count int64
					err = db.QueryRow("SELECT count(*) FROM calls").Scan(&count)
					db.Close()
					if err == nil {
						log.Printf("[CALL INIT] Found candidate call database: %s (contains %d calls)", dbFile, count)
						return dbFile, count, nil
					}
				}
			}
		}
	}

	return "", 0, errors.New("call database not found")
}

// SIM 卡槽映射（订阅 ID sub_id -> "卡1 (15374773057)"）
var simCache = make(map[int64]string)

func formatSIMLabel(slot int, number, displayName, carrier string) string {
	label := ""
	if slot >= 0 {
		label = fmt.Sprintf("卡%d", slot+1)
	}
	detail := strings.TrimSpace(number)
	if strings.HasPrefix(detail, "+86") {
		detail = strings.TrimPrefix(detail, "+86")
	}
	if detail == "" {
		detail = strings.TrimSpace(displayName)
	}
	if detail == "" {
		detail = strings.TrimSpace(carrier)
	}
	if label != "" && detail != "" {
		return fmt.Sprintf("%s (%s)", label, detail)
	}
	if label != "" {
		return label
	}
	return detail
}

func loadSIMMapFromDB(path string) map[int64]string {
	res := make(map[int64]string)
	db, err := openSQLiteDB(path)
	if err != nil {
		return res
	}
	defer db.Close()
	rows, err := db.Query("SELECT _id, COALESCE(sim_id, -1), COALESCE(number, ''), COALESCE(display_name, ''), COALESCE(carrier_name, '') FROM siminfo")
	if err != nil {
		return res
	}
	defer rows.Close()
	for rows.Next() {
		var subID int64
		var slot int
		var number, displayName, carrier string
		if err := rows.Scan(&subID, &slot, &number, &displayName, &carrier); err == nil {
			if lbl := formatSIMLabel(slot, number, displayName, carrier); lbl != "" {
				res[subID] = lbl
			}
		}
	}
	return res
}

func refreshSIMCache() {
	candidates := []string{
		"/data/user_de/0/com.android.providers.telephony/databases/telephony.db",
		"/data/data/com.android.providers.telephony/databases/telephony.db",
		"/data/user/0/com.android.providers.telephony/databases/telephony.db",
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if m := loadSIMMapFromDB(p); len(m) > 0 {
			simCache = m
			return
		}
	}
}

func resolveSIMInfo(subID int64, phoneAcctAddr string) string {
	if subID > 0 {
		if lbl, ok := simCache[subID]; ok {
			return lbl
		}
		refreshSIMCache()
		if lbl, ok := simCache[subID]; ok {
			return lbl
		}
	}
	addr := strings.TrimSpace(phoneAcctAddr)
	if strings.HasPrefix(addr, "+86") {
		addr = strings.TrimPrefix(addr, "+86")
	}
	if addr != "" {
		return addr
	}
	if subID > 0 {
		return fmt.Sprintf("SIM(%d)", subID)
	}
	return ""
}

func tableColumns(ctx context.Context, db *sql.DB, table string) map[string]bool {
	cols := make(map[string]bool)
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return cols
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var cname, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &cname, &ctype, &notnull, &dflt, &pk); err == nil {
			cols[cname] = true
		}
	}
	return cols
}

func smsSubIDExpr(cols map[string]bool) string {
	switch {
	case cols["sub_id"] && cols["sim_id"]:
		return "COALESCE(NULLIF(sub_id, -1), NULLIF(sim_id, -1), -1)"
	case cols["sub_id"]:
		return "COALESCE(sub_id, -1)"
	case cols["sim_id"]:
		return "COALESCE(sim_id, -1)"
	default:
		return "-1"
	}
}

func initTimezone() {
	tz := os.Getenv("TZ")
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	if loc, err := time.LoadLocation(tz); err == nil {
		time.Local = loc
	}
}

// In-memory message deduplication ring buffer (holds hash of last 50 sent messages/calls)
var sentHashes = make(map[string]bool)
var sentQueue []string

func hashRecord(address, body string) string {
	sum := md5.Sum([]byte(address + "::" + body))
	return hex.EncodeToString(sum[:])
}

func hasSent(address, body string) bool {
	return sentHashes[hashRecord(address, body)]
}

func markSent(address, body string) {
	h := hashRecord(address, body)
	if sentHashes[h] {
		return
	}
	sentHashes[h] = true
	sentQueue = append(sentQueue, h)
	if len(sentQueue) > 50 {
		oldest := sentQueue[0]
		sentQueue = sentQueue[1:]
		delete(sentHashes, oldest)
	}
}

func sendWithRetry(ctx context.Context, sender Sender, record smsRecord, maxAttempts int) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := sender.SendSMS(ctx, record); err != nil {
			lastErr = err
			if attempt < maxAttempts {
				delay := time.Duration(attempt) * 2 * time.Second
				var raErr *retryAfterError
				if errors.As(err, &raErr) && raErr.Delay > 0 {
					delay = raErr.Delay
					log.Printf("[RATE LIMIT 429] Waiting %s (Retry-After) before retry %d/%d", delay, attempt+1, maxAttempts)
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(delay):
				}
			}
			continue
		}
		return nil
	}
	return lastErr
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func buildBatchRecord(kind string, items []smsRecord) smsRecord {
	var b strings.Builder
	title := fmt.Sprintf("汇总 %d 条", len(items))
	if kind == "call" {
		fmt.Fprintf(&b, "共 %d 条未接/拒接来电：\n", len(items))
	} else {
		fmt.Fprintf(&b, "共 %d 条新短信：\n", len(items))
	}
	const maxTotalRunes = 3200
	shown := 0
	for _, it := range items {
		simTag := ""
		if it.SimInfo != "" {
			simTag = "[" + it.SimInfo + "] "
		}
		line := fmt.Sprintf("[%s] %s%s: %s\n", it.Time.Format("01-02 15:04"), simTag, it.Address, truncateRunes(it.Body, 120))
		if len([]rune(b.String()))+len([]rune(line)) > maxTotalRunes {
			fmt.Fprintf(&b, "…其余 %d 条已折叠", len(items)-shown)
			break
		}
		b.WriteString(line)
		shown++
	}
	return smsRecord{
		ID:      items[len(items)-1].ID,
		Address: title,
		Body:    strings.TrimSpace(b.String()),
		Type:    kind,
		Time:    items[len(items)-1].Time,
	}
}

func parseAllowedCallTypes(s string) []int {
	if strings.TrimSpace(s) == "" {
		return []int{3, 5}
	}
	var res []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if val, err := strconv.Atoi(part); err == nil {
			res = append(res, val)
		}
	}
	if len(res) == 0 {
		return []int{3, 5}
	}
	return res
}

func main() {
	initTimezone()

	var configPath string
	var testMode bool
	var scanMode bool
	flag.StringVar(&configPath, "config", "", "path to config.env")
	flag.BoolVar(&testMode, "test", false, "send the latest SMS and Call as a test")
	flag.BoolVar(&scanMode, "scan", false, "scan Android directories for all SMS and Call databases")
	flag.Parse()

	if scanMode {
		scanDatabases()
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, configPath, testMode); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("[FATAL] %v", err)
	}
}

func run(ctx context.Context, configPath string, testMode bool) error {
	cfg, actualConfigPath, err := loadConfig(configPath)
	if err != nil {
		return err
	}

	setupAndroidDNS(cfg.DNSServer)
	refreshSIMCache()
	if len(simCache) > 0 {
		log.Printf("[INIT] Loaded %d SIM slot mappings from telephony.db", len(simCache))
	}

	sender, err := newSenders(cfg)
	if err != nil {
		return err
	}

	// 1. 初始化短信数据库
	realDBPath, smsCount, err := findActiveDatabase(cfg.DBPath)
	if err != nil {
		return err
	}
	cfg.DBPath = realDBPath
	log.Printf("[INIT] Using SMS database: %s (total messages: %d)", cfg.DBPath, smsCount)

	smsDB, err := openSQLiteDBWithRetry(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open sms database %s: %w", cfg.DBPath, err)
	}
	defer smsDB.Close()

	// 2. 初始化通话记录数据库（如果启用）
	var callDB *sql.DB
	var lastCallID int64
	var canonicalCallDBPath string
	var callAllowedTypes []int

	var state forwarderState
	if cfg.StateFile != "" {
		state = loadState(cfg.StateFile)
	}

	if cfg.EnableCallForward {
		callAllowedTypes = parseAllowedCallTypes(cfg.CallForwardTypes)
		realCallDBPath, callCount, err := findActiveCallDatabase(cfg.CallDBPath)
		if err == nil {
			cfg.CallDBPath = realCallDBPath
			log.Printf("[INIT] Using Call database: %s (total records in 'calls': %d)", cfg.CallDBPath, callCount)
			cDB, err := openSQLiteDBWithRetry(ctx, cfg.CallDBPath)
			if err == nil {
				callDB = cDB
				defer callDB.Close()
				if state.CallID > 0 {
					lastCallID = state.CallID
				} else {
					lastCallID, err = loadOrInitializeLastCallID(ctx, callDB, cfg.LastCallPath)
					if err == nil {
						state.CallID = lastCallID
						_ = saveState(cfg.StateFile, state)
					}
				}
				if err == nil {
					log.Printf("[INIT] Starting Calls from last processed _id=%d (previous calls will not be resent)", lastCallID)
					if abs, err := filepath.Abs(cfg.CallDBPath); err == nil {
						if cPath, err := filepath.EvalSymlinks(abs); err == nil {
							canonicalCallDBPath = cPath
						} else {
							canonicalCallDBPath = abs
						}
					}
				} else {
					log.Printf("[CALL WARN] Failed to load or initialize last call id: %v", err)
				}
			} else {
				log.Printf("[CALL WARN] Failed to open call database %s: %v", cfg.CallDBPath, err)
			}
		} else {
			log.Printf("[CALL INFO] Call database not found or access restricted; continuing with SMS forwarding only.")
		}
	}

	// 测试模式
	if testMode {
		log.Printf("[TEST] Querying latest SMS to test forwarding...")
		var testRecord smsRecord
		var subID int64
		smsCols := tableColumns(ctx, smsDB, "sms")
		smsQuery := fmt.Sprintf("SELECT _id, address, body, %s FROM sms ORDER BY _id DESC LIMIT 1", smsSubIDExpr(smsCols))
		scanErr := smsDB.QueryRowContext(ctx, smsQuery).Scan(&testRecord.ID, &testRecord.Address, &testRecord.Body, &subID)
		if scanErr != nil {
			log.Printf("[TEST] No SMS found in database, sending simulated test message...")
			testRecord = smsRecord{
				ID:      9999,
				Address: "TEST_BOT",
				Body:    "这是一条来自 SMS Forwarder 的测试短信通知！配置正确！",
				Type:    "sms",
				Time:    time.Now(),
			}
		} else {
			testRecord.Type = "sms"
			testRecord.SimInfo = resolveSIMInfo(subID, "")
			testRecord.Time = time.Now()
		}
		log.Printf("[TEST] Sending SMS (_id=%d from %s): %s", testRecord.ID, testRecord.Address, testRecord.Body)
		if err := sender.SendSMS(ctx, testRecord); err != nil {
			return fmt.Errorf("test send sms failed: %w", err)
		}

		if callDB != nil {
			log.Printf("[TEST] Querying latest Call to test forwarding...")
			var testCall smsRecord
			var dateMs int64
			var duration, ctype int
			callQuery := "SELECT _id, number, date, duration, type FROM calls ORDER BY _id DESC LIMIT 1"
			cScanErr := callDB.QueryRowContext(ctx, callQuery).Scan(&testCall.ID, &testCall.Address, &dateMs, &duration, &ctype)

			if cScanErr == nil {
				testCall.Type = "call"
				testCall.Time = time.UnixMilli(dateMs)
				testCall.Body = fmt.Sprintf("未接来电 (测试响铃 %d 秒)", duration)
				log.Printf("[TEST] Sending Call (_id=%d from %s): %s", testCall.ID, testCall.Address, testCall.Body)
				_ = sender.SendSMS(ctx, testCall)
			}
		}

		log.Printf("[TEST SUCCESS] Test message(s) sent successfully!")
		return nil
	}

	var lastID int64
	if state.SMSID > 0 {
		lastID = state.SMSID
	} else {
		lastID, err = loadOrInitializeLastID(ctx, smsDB, cfg.LastMsgPath)
		if err != nil {
			return err
		}
		state.SMSID = lastID
		_ = saveState(cfg.StateFile, state)
	}
	log.Printf("[INIT] Starting SMS from last processed _id=%d (max_age=%s, batch_threshold=%d, send_interval=%s)", lastID, cfg.MaxAge, cfg.BatchThreshold, cfg.SendInterval)

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create file watcher: %w", err)
	}
	defer watcher.Close()

	// 监控 SMS 目录和文件 (不监控 -journal 文件，防止 SQLite 读锁递归触发)
	smsAbsPath, err := filepath.Abs(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("resolve database path: %w", err)
	}
	canonicalSMSPath, err := filepath.EvalSymlinks(smsAbsPath)
	if err != nil {
		canonicalSMSPath = smsAbsPath
	}
	smsWalPath := canonicalSMSPath + "-wal"
	smsWatchDir := filepath.Dir(canonicalSMSPath)

	watched := map[string]bool{}
	if err := addWatch(watcher, watched, smsWatchDir); err != nil {
		return err
	}
	_ = addWatchIfExists(watcher, watched, canonicalSMSPath)
	_ = addWatchIfExists(watcher, watched, smsWalPath)

	// 监控 Call 目录和文件（如果开启）
	if canonicalCallDBPath != "" {
		callWatchDir := filepath.Dir(canonicalCallDBPath)
		_ = addWatch(watcher, watched, callWatchDir)
		_ = addWatchIfExists(watcher, watched, canonicalCallDBPath)
		_ = addWatchIfExists(watcher, watched, canonicalCallDBPath+"-wal")
		log.Printf("[READY] Watching Call directory: %s", callWatchDir)
	}

	if actualConfigPath != "" {
		configDir := filepath.Dir(actualConfigPath)
		if err := addWatch(watcher, watched, configDir); err != nil {
			log.Printf("[WARN] Failed to watch config directory %s: %v", configDir, err)
		} else {
			log.Printf("[READY] Hot-reload enabled for config: %s", actualConfigPath)
		}
	}

	testTriggerPath := "/data/adb/sms_tg_forwarder/test"
	testCallTriggerPath := "/data/adb/sms_tg_forwarder/test_call"
	_ = os.Remove(testTriggerPath)
	_ = os.Remove(testCallTriggerPath)
	triggerDir := filepath.Dir(testTriggerPath)
	if err := addWatchIfExists(watcher, watched, triggerDir); err != nil {
		log.Printf("[WARN] Failed to watch trigger directory %s: %v", triggerDir, err)
	}

	hupChan := make(chan os.Signal, 1)
	signal.Notify(hupChan, syscall.SIGHUP)

	processSMS := func() {
		nextLastID, maxTs, err := processNewMessagesWithOpts(ctx, smsDB, sender, cfg.LastMsgPath, lastID, state.SMSTs, forwardOpts{
			MaxAge:         cfg.MaxAge,
			BatchThreshold: cfg.BatchThreshold,
			SendInterval:   cfg.SendInterval,
		})
		if err != nil {
			log.Printf("[ERROR] Process new SMS: %v", err)
			return
		}
		if nextLastID != lastID || maxTs != state.SMSTs {
			lastID = nextLastID
			state.SMSID = lastID
			state.SMSTs = maxTs
			_ = saveState(cfg.StateFile, state)
		}
	}

	processCall := func() {
		if callDB == nil {
			return
		}
		nextLastCallID, maxTs, err := processNewCallsWithOpts(ctx, callDB, sender, cfg.LastCallPath, lastCallID, state.CallTs, callAllowedTypes, forwardOpts{
			MaxAge:         cfg.MaxAge,
			BatchThreshold: cfg.BatchThreshold,
			SendInterval:   cfg.SendInterval,
		})
		if err != nil {
			log.Printf("[ERROR] Process new calls: %v", err)
			return
		}
		if nextLastCallID != lastCallID || maxTs != state.CallTs {
			lastCallID = nextLastCallID
			state.CallID = lastCallID
			state.CallTs = maxTs
			_ = saveState(cfg.StateFile, state)
		}
	}

	smsDebounce := time.NewTimer(time.Hour)
	if !smsDebounce.Stop() {
		<-smsDebounce.C
	}

	callDebounce := time.NewTimer(time.Hour)
	if !callDebounce.Stop() {
		<-callDebounce.C
	}

	configDebounce := time.NewTimer(time.Hour)
	if !configDebounce.Stop() {
		<-configDebounce.C
	}

	doReload := func() {
		log.Printf("[HOT-RELOAD] Reloading configuration from %s...", actualConfigPath)
		newCfg, _, err := loadConfig(actualConfigPath)
		if err != nil {
			log.Printf("[HOT-RELOAD ERROR] Failed to parse config: %v (keeping current config)", err)
			return
		}
		newSender, err := newSenders(newCfg)
		if err != nil {
			log.Printf("[HOT-RELOAD ERROR] Failed to initialize senders: %v (keeping current config)", err)
			return
		}
		cfg = newCfg
		sender = newSender
		if cfg.EnableCallForward {
			callAllowedTypes = parseAllowedCallTypes(cfg.CallForwardTypes)
		}
		log.Printf("[HOT-RELOAD SUCCESS] Configuration reloaded and applied successfully!")
	}

	log.Printf("[READY] Watching SMS directory: %s", smsWatchDir)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-hupChan:
			log.Printf("[SIGNAL] Received SIGHUP, reloading configuration...")
			doReload()
		case <-configDebounce.C:
			doReload()
		case <-smsDebounce.C:
			processSMS()
		case <-callDebounce.C:
			processCall()
		case event, ok := <-watcher.Events:
			if !ok {
				return nil
			}

			// 测试触发判断 (短信)
			if filepath.Clean(event.Name) == testTriggerPath && event.Op&(fsnotify.Create|fsnotify.Write) != 0 {
				if _, err := os.Stat(testTriggerPath); err == nil {
					_ = os.Remove(testTriggerPath)
					log.Printf("[TEST TRIGGER] Found %s, sending latest SMS...", testTriggerPath)
					var testRecord smsRecord
					var subID int64
					smsCols := tableColumns(ctx, smsDB, "sms")
					q := fmt.Sprintf("SELECT _id, address, body, %s FROM sms ORDER BY _id DESC LIMIT 1", smsSubIDExpr(smsCols))
					if qErr := smsDB.QueryRowContext(ctx, q).Scan(&testRecord.ID, &testRecord.Address, &testRecord.Body, &subID); qErr == nil {
						testRecord.Type = "sms"
						testRecord.SimInfo = resolveSIMInfo(subID, "")
						testRecord.Time = time.Now()
					} else {
						testRecord = smsRecord{ID: 9999, Address: "TEST_BOT", Body: "测试短信通知", Type: "sms", Time: time.Now()}
					}
					if sErr := sender.SendSMS(ctx, testRecord); sErr != nil {
						log.Printf("[TEST TRIGGER ERROR] Failed to send test SMS: %v", sErr)
					} else {
						log.Printf("[TEST TRIGGER SUCCESS] Test SMS _id=%d sent!", testRecord.ID)
					}
				}
				continue
			}

			// 测试触发判断 (来电)
			if filepath.Clean(event.Name) == testCallTriggerPath && event.Op&(fsnotify.Create|fsnotify.Write) != 0 {
				if _, err := os.Stat(testCallTriggerPath); err == nil {
					_ = os.Remove(testCallTriggerPath)
					log.Printf("[TEST TRIGGER] Found %s, sending simulated call...", testCallTriggerPath)
					testCall := smsRecord{
						ID:      8888,
						Address: "13800138000",
						Body:    "未接来电 (响铃 18 秒)",
						Type:    "call",
						Time:    time.Now(),
					}
					if callDB != nil {
						var dateMs int64
						var duration, ctype int
						cq := "SELECT _id, number, date, duration, type FROM calls ORDER BY _id DESC LIMIT 1"
						if cqErr := callDB.QueryRowContext(ctx, cq).Scan(&testCall.ID, &testCall.Address, &dateMs, &duration, &ctype); cqErr == nil {
							testCall.Time = time.UnixMilli(dateMs)
							testCall.Body = fmt.Sprintf("未接来电 (响铃 %d 秒)", duration)
						}
					}
					if sErr := sender.SendSMS(ctx, testCall); sErr != nil {
						log.Printf("[TEST TRIGGER ERROR] Failed to send test Call: %v", sErr)
					} else {
						log.Printf("[TEST TRIGGER SUCCESS] Test Call _id=%d sent!", testCall.ID)
					}
				}
				continue
			}

			// 配置文件变动
			if actualConfigPath != "" {
				cleanEventName := filepath.Clean(event.Name)
				if cleanEventName == actualConfigPath || cleanEventName == filepath.Base(actualConfigPath) {
					if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) != 0 {
						log.Printf("[CONFIG EVENT] Detected modification on %s, scheduling reload...", actualConfigPath)
						resetTimer(configDebounce, 500*time.Millisecond)
						continue
					}
				}
			}

			// 检查是否属于 SMS 数据库变动
			if isRelevantEvent(event, canonicalSMSPath) {
				if event.Op&(fsnotify.Rename|fsnotify.Remove) != 0 {
					markUnwatched(watcher, watched, event.Name)
				}
				_ = addWatchIfExists(watcher, watched, canonicalSMSPath)
				_ = addWatchIfExists(watcher, watched, smsWalPath)
				resetTimer(smsDebounce, debounceDelay)
				continue
			}

			// 检查是否属于 Call 数据库变动
			if canonicalCallDBPath != "" && isRelevantEvent(event, canonicalCallDBPath) {
				if event.Op&(fsnotify.Rename|fsnotify.Remove) != 0 {
					markUnwatched(watcher, watched, event.Name)
				}
				_ = addWatchIfExists(watcher, watched, canonicalCallDBPath)
				_ = addWatchIfExists(watcher, watched, canonicalCallDBPath+"-wal")
				resetTimer(callDebounce, debounceDelay)
				continue
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			log.Printf("[ERROR] Watcher error: %v", err)
		}
	}
}

func loadConfig(configPath string) (config, string, error) {
	envMap := make(map[string]string)
	candidates := []string{
		configPath,
		os.Getenv("CONFIG_FILE"),
		"/data/adb/modules/sms_tg_forwarder/config.env",
		"./config.env",
	}

	actualConfigPath := ""
	for _, path := range candidates {
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			actualConfigPath, _ = filepath.Abs(path)
			envMap = loadEnvFile(actualConfigPath)
			break
		}
	}

	get := func(key, fallback string) string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
		if v, ok := envMap[key]; ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return fallback
	}

	// 兼容支持 LAST_MSG_PATH 与旧的 LAST_ID_PATH
	lastMsgPath := get("LAST_MSG_PATH", "")
	if lastMsgPath == "" {
		lastMsgPath = get("LAST_ID_PATH", defaultLastMsgPath)
	}

	// 兼容支持 LAST_CALL_PATH 与旧的 LAST_CALL_ID_PATH
	lastCallPath := get("LAST_CALL_PATH", "")
	if lastCallPath == "" {
		lastCallPath = get("LAST_CALL_ID_PATH", defaultLastCallPath)
	}

	cfg := config{
		DBPath:           get("DB_PATH", ""),
		LastMsgPath:      lastMsgPath,
		DNSServer:        get("DNS_SERVER", ""),
		ProxyURL:         get("PROXY_URL", ""),
		TelegramBotToken: get("TELEGRAM_BOT_TOKEN", ""),
		TelegramChatID:   get("TELEGRAM_CHAT_ID", ""),
		AppriseURL:       get("APPRISE_URL", ""),
		AppriseURLs:      get("APPRISE_URLS", ""),
		AppriseTitle:     get("APPRISE_TITLE", ""),
		AppriseType:      get("APPRISE_TYPE", "info"),
		AppriseFormat:    get("APPRISE_FORMAT", "text"),
		WebhookURL:       get("WEBHOOK_URL", ""),
		WebhookMethod:    get("WEBHOOK_METHOD", "POST"),
		WebhookHeaders:   get("WEBHOOK_HEADERS", ""),
		WebhookBody:      get("WEBHOOK_BODY", ""),
		CACertFile:       get("CA_CERT_FILE", ""),
		CACertDir:        get("CA_CERT_DIR", defaultCACertDir),

		// Bark
		BarkKey:    get("BARK_KEY", ""),
		BarkServer: get("BARK_SERVER", "https://api.day.app"),
		BarkGroup:  get("BARK_GROUP", "短信转发"),
		BarkSound:  get("BARK_SOUND", ""),
		BarkIcon:   get("BARK_ICON", ""),

		// 企业微信群机器人
		WechatWebhook: get("WECHAT_WEBHOOK", get("WX_WEBHOOK", "")),

		// 通话记录
		CallDBPath:       get("CALL_DB_PATH", ""),
		CallForwardTypes: get("CALL_FORWARD_TYPES", "3,5"),
		LastCallPath:     lastCallPath,

		// 防积压与 429 限流保护
		StateFile: get("STATE_FILE", defaultStatePath),
	}

	maxAgeMin, err := strconv.Atoi(get("MAX_AGE_MINUTES", strconv.Itoa(defaultMaxAgeMinutes)))
	if err != nil || maxAgeMin < 0 {
		maxAgeMin = defaultMaxAgeMinutes
	}
	cfg.MaxAge = time.Duration(maxAgeMin) * time.Minute

	batchThresh, err := strconv.Atoi(get("BATCH_THRESHOLD", strconv.Itoa(defaultBatchThreshold)))
	if err != nil || batchThresh <= 0 {
		batchThresh = defaultBatchThreshold
	}
	cfg.BatchThreshold = batchThresh

	intervalMs, err := strconv.Atoi(get("SEND_INTERVAL_MS", strconv.Itoa(defaultSendIntervalMs)))
	if err != nil || intervalMs < 0 {
		intervalMs = defaultSendIntervalMs
	}
	cfg.SendInterval = time.Duration(intervalMs) * time.Millisecond

	enableCallStr := get("ENABLE_CALL_FORWARD", "true")
	cfg.EnableCallForward, _ = strconv.ParseBool(enableCallStr)

	barkUseProxy, _ := strconv.ParseBool(get("BARK_USE_PROXY", "false"))
	cfg.BarkUseProxy = barkUseProxy

	wechatUseProxy, _ := strconv.ParseBool(get("WECHAT_USE_PROXY", "false"))
	cfg.WechatUseProxy = wechatUseProxy

	tlsInsecure, _ := strconv.ParseBool(get("TLS_INSECURE_SKIP_VERIFY", "false"))
	cfg.TLSInsecure = tlsInsecure

	appriseUseProxy, _ := strconv.ParseBool(get("APPRISE_USE_PROXY", "false"))
	cfg.AppriseUseProxy = appriseUseProxy

	webhookUseProxy, _ := strconv.ParseBool(get("WEBHOOK_USE_PROXY", "false"))
	cfg.WebhookUseProxy = webhookUseProxy

	hasTelegram := cfg.TelegramBotToken != "" && cfg.TelegramChatID != ""
	hasApprise := cfg.AppriseURL != ""
	hasWebhook := cfg.WebhookURL != ""
	hasBark := cfg.BarkKey != ""
	hasWechat := cfg.WechatWebhook != ""

	if !hasTelegram && !hasApprise && !hasWebhook && !hasBark && !hasWechat {
		return config{}, actualConfigPath, errors.New("at least one destination must be configured: set BARK_KEY, WECHAT_WEBHOOK, APPRISE_URL, WEBHOOK_URL, or (TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID)")
	}

	return cfg, actualConfigPath, nil
}

func loadOrInitializeLastID(ctx context.Context, db *sql.DB, path string) (int64, error) {
	var maxID int64
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(_id), 0) FROM sms`).Scan(&maxID)

	// 优先读取目标路径，如不存在则尝试读取旧格式兼容文件 ./last_id.txt
	checkPaths := []string{path}
	if filepath.Base(path) == "last_msg.txt" {
		checkPaths = append(checkPaths, filepath.Join(filepath.Dir(path), "last_id.txt"))
	}

	for _, p := range checkPaths {
		data, err := os.ReadFile(p)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			lastLine := strings.TrimSpace(lines[len(lines)-1])
			if lastID, err := strconv.ParseInt(lastLine, 10, 64); err == nil {
				if lastID > maxID {
					_ = writeLastID(path, maxID)
					return maxID, nil
				}
				_ = writeLastID(path, lastID)
				return lastID, nil
			}
		}
	}

	_ = writeLastID(path, maxID)
	return maxID, nil
}

func loadOrInitializeLastCallID(ctx context.Context, db *sql.DB, path string) (int64, error) {
	var maxID int64
	_ = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(_id), 0) FROM calls`).Scan(&maxID)

	checkPaths := []string{path}
	if filepath.Base(path) == "last_call.txt" {
		checkPaths = append(checkPaths, filepath.Join(filepath.Dir(path), "last_call_id.txt"))
	}

	for _, p := range checkPaths {
		data, err := os.ReadFile(p)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			lastLine := strings.TrimSpace(lines[len(lines)-1])
			if lastID, err := strconv.ParseInt(lastLine, 10, 64); err == nil {
				if lastID > maxID {
					_ = writeLastID(path, maxID)
					return maxID, nil
				}
				_ = writeLastID(path, lastID)
				return lastID, nil
			}
		}
	}

	_ = writeLastID(path, maxID)
	return maxID, nil
}

type forwardOpts struct {
	MaxAge         time.Duration
	BatchThreshold int
	SendInterval   time.Duration
}

func processNewMessages(ctx context.Context, db *sql.DB, sender Sender, lastMsgPath string, lastID int64) (int64, error) {
	nextID, _, err := processNewMessagesWithOpts(ctx, db, sender, lastMsgPath, lastID, 0, forwardOpts{BatchThreshold: 0})
	return nextID, err
}

func processNewMessagesWithOpts(ctx context.Context, db *sql.DB, sender Sender, lastMsgPath string, lastID int64, lastTs int64, opts forwardOpts) (int64, int64, error) {
	var maxIDInDB int64
	_ = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(_id), 0) FROM sms").Scan(&maxIDInDB)

	if lastID > maxIDInDB {
		log.Printf("[WARN] Stored last_msg (%d) > current max_id in DB (%d). Adjusting to %d", lastID, maxIDInDB, maxIDInDB)
		_ = writeLastID(lastMsgPath, maxIDInDB)
		return maxIDInDB, lastTs, nil
	}

	smsCols := tableColumns(ctx, db, "sms")
	query := fmt.Sprintf("SELECT _id, type, address, body, COALESCE(date, 0), %s FROM sms WHERE _id > ? ORDER BY _id ASC", smsSubIDExpr(smsCols))
	rows, err := db.QueryContext(ctx, query, lastID)
	if err != nil {
		return lastID, lastTs, fmt.Errorf("query sms records after _id=%d: %w", lastID, err)
	}
	defer rows.Close()

	now := time.Now()
	currentLastID := lastID
	currentLastTs := lastTs
	maxSeenID := lastID
	maxSeenTs := lastTs
	var pending []smsRecord
	var pendingTs []int64

	for rows.Next() {
		var id int64
		var msgType int
		var address, body string
		var dateMs int64
		var subID int64

		if err := rows.Scan(&id, &msgType, &address, &body, &dateMs, &subID); err != nil {
			log.Printf("[WARN] Scan sms row error: %v", err)
			continue
		}
		if id > maxSeenID {
			maxSeenID = id
		}
		if dateMs > maxSeenTs {
			maxSeenTs = dateMs
		}

		// msgType == 2 is user outgoing sent SMS
		if msgType == 2 {
			log.Printf("[SKIP] Skipping outgoing/sent SMS (_id=%d, type=2)", id)
			if len(pending) == 0 {
				currentLastID = id
				if dateMs > currentLastTs {
					currentLastTs = dateMs
				}
				_ = writeLastID(lastMsgPath, id)
			}
			continue
		}

		smsTime := now
		if dateMs > 0 {
			smsTime = time.UnixMilli(dateMs)
		}

		// 过期积压过滤（MAX_AGE_MINUTES）
		if opts.MaxAge > 0 && dateMs > 0 && now.Sub(smsTime) > opts.MaxAge {
			log.Printf("[EXPIRED] Skipping stale SMS _id=%d from %s (age=%s > %s)", id, address, now.Sub(smsTime).Round(time.Minute), opts.MaxAge)
			if len(pending) == 0 {
				currentLastID = id
				if dateMs > currentLastTs {
					currentLastTs = dateMs
				}
				_ = writeLastID(lastMsgPath, id)
			}
			continue
		}

		if hasSent(address, body) {
			log.Printf("[DEDUP] Skipping already-sent identical message (_id=%d from %s)", id, address)
			if len(pending) == 0 {
				currentLastID = id
				if dateMs > currentLastTs {
					currentLastTs = dateMs
				}
				_ = writeLastID(lastMsgPath, id)
			}
			continue
		}

		pending = append(pending, smsRecord{
			ID:      id,
			Address: address,
			Body:    body,
			Type:    "sms",
			SimInfo: resolveSIMInfo(subID, ""),
			Time:    smsTime,
		})
		pendingTs = append(pendingTs, dateMs)
	}
	if err := rows.Err(); err != nil {
		return currentLastID, currentLastTs, fmt.Errorf("iterate sms records: %w", err)
	}

	if len(pending) == 0 {
		if maxSeenID > currentLastID {
			currentLastID = maxSeenID
			if maxSeenTs > currentLastTs {
				currentLastTs = maxSeenTs
			}
			_ = writeLastID(lastMsgPath, currentLastID)
		}
		return currentLastID, currentLastTs, nil
	}

	// 积压超过阈值时合并成 1 条摘要推送，彻底避免刷屏与 429
	if opts.BatchThreshold > 0 && len(pending) > opts.BatchThreshold {
		digest := buildBatchRecord("sms", pending)
		log.Printf("[BATCH SENDING] Merging %d SMS records (_id=%d..%d) into 1 digest...", len(pending), pending[0].ID, pending[len(pending)-1].ID)
		if err := sendWithRetry(ctx, sender, digest, 3); err != nil {
			log.Printf("[ERROR] Failed to send SMS digest (cursor kept at %d): %v", currentLastID, err)
			return currentLastID, currentLastTs, fmt.Errorf("send sms digest: %w", err)
		}
		for _, rec := range pending {
			markSent(rec.Address, rec.Body)
		}
		currentLastID = maxSeenID
		if maxSeenTs > currentLastTs {
			currentLastTs = maxSeenTs
		}
		_ = writeLastID(lastMsgPath, currentLastID)
		log.Printf("[FORWARD SUCCESS] SMS digest (%d items, up to _id=%d) forwarded!", len(pending), currentLastID)
		return currentLastID, currentLastTs, nil
	}

	for i, record := range pending {
		if i > 0 && opts.SendInterval > 0 {
			select {
			case <-ctx.Done():
				return currentLastID, currentLastTs, ctx.Err()
			case <-time.After(opts.SendInterval):
			}
		}
		log.Printf("[SENDING] Dispatching SMS _id=%d from %s to notification channels...", record.ID, record.Address)
		if err := sendWithRetry(ctx, sender, record, 3); err != nil {
			log.Printf("[ERROR] Failed to send SMS _id=%d after retries (cursor kept at %d): %v", record.ID, currentLastID, err)
			return currentLastID, currentLastTs, fmt.Errorf("send sms _id=%d: %w", record.ID, err)
		}
		markSent(record.Address, record.Body)
		if pendingTs[i] > currentLastTs {
			currentLastTs = pendingTs[i]
		}
		currentLastID = record.ID
		_ = writeLastID(lastMsgPath, currentLastID)
		log.Printf("[FORWARD SUCCESS] SMS _id=%d from %s forwarded successfully!", record.ID, record.Address)
	}
	if maxSeenID > currentLastID {
		currentLastID = maxSeenID
		if maxSeenTs > currentLastTs {
			currentLastTs = maxSeenTs
		}
		_ = writeLastID(lastMsgPath, currentLastID)
	}

	return currentLastID, currentLastTs, nil
}

func processNewCalls(ctx context.Context, db *sql.DB, sender Sender, lastCallPath string, lastCallID int64, allowedTypes []int) (int64, error) {
	nextID, _, err := processNewCallsWithOpts(ctx, db, sender, lastCallPath, lastCallID, 0, allowedTypes, forwardOpts{BatchThreshold: 0})
	return nextID, err
}

func processNewCallsWithOpts(ctx context.Context, db *sql.DB, sender Sender, lastCallPath string, lastCallID int64, lastCallTs int64, allowedTypes []int, opts forwardOpts) (int64, int64, error) {
	var maxIDInDB int64
	_ = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(_id), 0) FROM calls").Scan(&maxIDInDB)

	if lastCallID > maxIDInDB {
		log.Printf("[CALL WARN] Stored last_call (%d) > current max_id in DB (%d). Adjusting to %d", lastCallID, maxIDInDB, maxIDInDB)
		_ = writeLastID(lastCallPath, maxIDInDB)
		return maxIDInDB, lastCallTs, nil
	}

	// 动态检测 calls 表可选字段（name / subscription_id / phone_account_address）
	callCols := tableColumns(ctx, db, "calls")
	nameSelect := "'' AS name"
	if callCols["name"] {
		nameSelect = "COALESCE(name, '') AS name"
	}
	subSelect := "-1 AS sub_id"
	if callCols["subscription_id"] {
		subSelect = "COALESCE(CAST(subscription_id AS INTEGER), -1) AS sub_id"
	}
	acctSelect := "'' AS acct_addr"
	if callCols["phone_account_address"] {
		acctSelect = "COALESCE(phone_account_address, '') AS acct_addr"
	}

	query := fmt.Sprintf("SELECT _id, number, date, duration, type, %s, %s, %s FROM calls WHERE _id > ? ORDER BY _id ASC", nameSelect, subSelect, acctSelect)
	rows, err := db.QueryContext(ctx, query, lastCallID)
	if err != nil {
		return lastCallID, lastCallTs, fmt.Errorf("query calls after _id=%d: %w", lastCallID, err)
	}
	defer rows.Close()

	typeMap := make(map[int]bool)
	for _, t := range allowedTypes {
		typeMap[t] = true
	}

	now := time.Now()
	currentLastID := lastCallID
	currentLastTs := lastCallTs
	maxSeenID := lastCallID
	maxSeenTs := lastCallTs
	var pending []smsRecord
	var pendingKeys []string
	var pendingTs []int64

	for rows.Next() {
		var id int64
		var number string
		var dateMs int64
		var duration int
		var callType int
		var callerName string
		var subID int64
		var acctAddr string

		if err := rows.Scan(&id, &number, &dateMs, &duration, &callType, &callerName, &subID, &acctAddr); err != nil {
			log.Printf("[CALL WARN] Scan call row error: %v", err)
			continue
		}
		if id > maxSeenID {
			maxSeenID = id
		}
		if dateMs > maxSeenTs {
			maxSeenTs = dateMs
		}

		if !typeMap[callType] {
			if len(pending) == 0 {
				currentLastID = id
				if dateMs > currentLastTs {
					currentLastTs = dateMs
				}
				_ = writeLastID(lastCallPath, id)
			}
			continue
		}

		callTime := time.UnixMilli(dateMs)
		if dateMs <= 0 {
			callTime = now
		}

		if opts.MaxAge > 0 && dateMs > 0 && now.Sub(callTime) > opts.MaxAge {
			log.Printf("[CALL EXPIRED] Skipping stale call _id=%d from %s (age=%s > %s)", id, number, now.Sub(callTime).Round(time.Minute), opts.MaxAge)
			if len(pending) == 0 {
				currentLastID = id
				if dateMs > currentLastTs {
					currentLastTs = dateMs
				}
				_ = writeLastID(lastCallPath, id)
			}
			continue
		}

		callerIdentity := number
		if callerName != "" && callerName != number {
			callerIdentity = fmt.Sprintf("%s (%s)", callerName, number)
		}

		var detail string
		switch callType {
		case 3:
			if duration > 0 {
				detail = fmt.Sprintf("未接来电 (响铃 %d 秒)", duration)
			} else {
				detail = "未接来电"
			}
		case 5:
			detail = "拒接来电"
		case 1:
			detail = fmt.Sprintf("已接来电 (通话 %d 秒)", duration)
		case 6:
			detail = "拦截来电"
		default:
			detail = fmt.Sprintf("电话来电 (代码 %d)", callType)
		}

		dedupKey := detail + "::" + strconv.FormatInt(dateMs, 10)
		if hasSent(callerIdentity, dedupKey) {
			log.Printf("[CALL DEDUP] Skipping duplicate call (_id=%d from %s)", id, callerIdentity)
			if len(pending) == 0 {
				currentLastID = id
				if dateMs > currentLastTs {
					currentLastTs = dateMs
				}
				_ = writeLastID(lastCallPath, id)
			}
			continue
		}

		pending = append(pending, smsRecord{
			ID:      id,
			Address: callerIdentity,
			Body:    detail,
			Type:    "call",
			SimInfo: resolveSIMInfo(subID, acctAddr),
			Time:    callTime,
		})
		pendingKeys = append(pendingKeys, dedupKey)
		pendingTs = append(pendingTs, dateMs)
	}
	if err := rows.Err(); err != nil {
		return currentLastID, currentLastTs, fmt.Errorf("iterate call records: %w", err)
	}

	if len(pending) == 0 {
		if maxSeenID > currentLastID {
			currentLastID = maxSeenID
			if maxSeenTs > currentLastTs {
				currentLastTs = maxSeenTs
			}
			_ = writeLastID(lastCallPath, currentLastID)
		}
		return currentLastID, currentLastTs, nil
	}

	if opts.BatchThreshold > 0 && len(pending) > opts.BatchThreshold {
		digest := buildBatchRecord("call", pending)
		log.Printf("[CALL BATCH SENDING] Merging %d call records (_id=%d..%d) into 1 digest...", len(pending), pending[0].ID, pending[len(pending)-1].ID)
		if err := sendWithRetry(ctx, sender, digest, 3); err != nil {
			log.Printf("[CALL ERROR] Failed to send call digest (cursor kept at %d): %v", currentLastID, err)
			return currentLastID, currentLastTs, fmt.Errorf("send call digest: %w", err)
		}
		for i, rec := range pending {
			markSent(rec.Address, pendingKeys[i])
		}
		currentLastID = maxSeenID
		if maxSeenTs > currentLastTs {
			currentLastTs = maxSeenTs
		}
		_ = writeLastID(lastCallPath, currentLastID)
		log.Printf("[CALL FORWARD SUCCESS] Call digest (%d items, up to _id=%d) forwarded!", len(pending), currentLastID)
		return currentLastID, currentLastTs, nil
	}

	for i, record := range pending {
		if i > 0 && opts.SendInterval > 0 {
			select {
			case <-ctx.Done():
				return currentLastID, currentLastTs, ctx.Err()
			case <-time.After(opts.SendInterval):
			}
		}
		log.Printf("[CALL SENDING] Dispatching call notification _id=%d from %s...", record.ID, record.Address)
		if err := sendWithRetry(ctx, sender, record, 3); err != nil {
			log.Printf("[CALL ERROR] Failed to send call notification _id=%d after retries (cursor kept at %d): %v", record.ID, currentLastID, err)
			return currentLastID, currentLastTs, fmt.Errorf("send call notification _id=%d: %w", record.ID, err)
		}
		markSent(record.Address, pendingKeys[i])
		if pendingTs[i] > currentLastTs {
			currentLastTs = pendingTs[i]
		}
		currentLastID = record.ID
		_ = writeLastID(lastCallPath, currentLastID)
		log.Printf("[CALL FORWARD SUCCESS] Call notification _id=%d from %s forwarded successfully!", record.ID, record.Address)
	}
	if maxSeenID > currentLastID {
		currentLastID = maxSeenID
		if maxSeenTs > currentLastTs {
			currentLastTs = maxSeenTs
		}
		_ = writeLastID(lastCallPath, currentLastID)
	}

	return currentLastID, currentLastTs, nil
}

func writeLastID(path string, id int64) error {
	tmpPath := path + ".tmp"
	data := []byte(strconv.FormatInt(id, 10) + "\n")

	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return fmt.Errorf("write temporary last id file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace last id file: %w", err)
	}
	return nil
}

func newSenders(cfg config) (Sender, error) {
	var senders []Sender

	tlsConfig, err := newTLSConfig(cfg)
	if err != nil {
		return nil, err
	}

	var proxyTransport *http.Transport
	if cfg.ProxyURL != "" {
		proxyURL, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("parse proxy url: %w", err)
		}
		proxyTransport = &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: tlsConfig,
		}
	}

	directTransport := &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		TLSClientConfig: tlsConfig,
	}

	// 1. Telegram
	if cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" {
		transport := directTransport
		if proxyTransport != nil {
			transport = proxyTransport
		}
		senders = append(senders, &telegramSender{
			apiURL: fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", cfg.TelegramBotToken),
			chatID: cfg.TelegramChatID,
			client: &http.Client{
				Timeout:   30 * time.Second,
				Transport: transport,
			},
		})
	}

	// 2. Bark
	if cfg.BarkKey != "" {
		transport := directTransport
		if cfg.BarkUseProxy && proxyTransport != nil {
			transport = proxyTransport
		}
		server := cfg.BarkServer
		if server == "" {
			server = "https://api.day.app"
		}
		senders = append(senders, &barkSender{
			serverURL: server,
			deviceKey: cfg.BarkKey,
			group:     cfg.BarkGroup,
			sound:     cfg.BarkSound,
			icon:      cfg.BarkIcon,
			client: &http.Client{
				Timeout:   30 * time.Second,
				Transport: transport,
			},
		})
	}

	// 3. 企业微信群机器人
	if cfg.WechatWebhook != "" {
		transport := directTransport
		if cfg.WechatUseProxy && proxyTransport != nil {
			transport = proxyTransport
		}
		senders = append(senders, &wechatSender{
			webhookURL: cfg.WechatWebhook,
			client: &http.Client{
				Timeout:   30 * time.Second,
				Transport: transport,
			},
		})
	}

	// 4. Apprise
	if cfg.AppriseURL != "" {
		transport := directTransport
		if cfg.AppriseUseProxy && proxyTransport != nil {
			transport = proxyTransport
		}
		senders = append(senders, &appriseSender{
			apiURL:  cfg.AppriseURL,
			urls:    cfg.AppriseURLs,
			title:   cfg.AppriseTitle,
			msgType: cfg.AppriseType,
			format:  cfg.AppriseFormat,
			client: &http.Client{
				Timeout:   30 * time.Second,
				Transport: transport,
			},
		})
	}

	// 5. 通用 Webhook
	if cfg.WebhookURL != "" {
		transport := directTransport
		if cfg.WebhookUseProxy && proxyTransport != nil {
			transport = proxyTransport
		}
		senders = append(senders, &webhookSender{
			rawURL:       cfg.WebhookURL,
			method:       cfg.WebhookMethod,
			headers:      cfg.WebhookHeaders,
			bodyTemplate: cfg.WebhookBody,
			client: &http.Client{
				Timeout:   30 * time.Second,
				Transport: transport,
			},
		})
	}

	if len(senders) == 0 {
		return nil, errors.New("no valid senders configured")
	}

	return &multiSender{senders: senders}, nil
}

func newTLSConfig(cfg config) (*tls.Config, error) {
	rootCAs, err := x509.SystemCertPool()
	if err != nil || rootCAs == nil {
		rootCAs = x509.NewCertPool()
	}

	if cfg.CACertFile != "" {
		certBytes, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("read ca cert file %s: %w", cfg.CACertFile, err)
		}
		if !rootCAs.AppendCertsFromPEM(certBytes) {
			return nil, fmt.Errorf("append ca cert %s: invalid cert format", cfg.CACertFile)
		}
	}

	if cfg.CACertDir != "" {
		entries, err := os.ReadDir(cfg.CACertDir)
		if err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				certBytes, err := os.ReadFile(filepath.Join(cfg.CACertDir, entry.Name()))
				if err == nil {
					rootCAs.AppendCertsFromPEM(certBytes)
				}
			}
		}
	}

	return &tls.Config{
		RootCAs:            rootCAs,
		InsecureSkipVerify: cfg.TLSInsecure,
	}, nil
}

func addWatch(w *fsnotify.Watcher, watched map[string]bool, path string) error {
	if watched[path] {
		return nil
	}
	if err := w.Add(path); err != nil {
		return err
	}
	watched[path] = true
	return nil
}

func addWatchIfExists(w *fsnotify.Watcher, watched map[string]bool, path string) error {
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	return addWatch(w, watched, path)
}

func markUnwatched(w *fsnotify.Watcher, watched map[string]bool, path string) {
	delete(watched, path)
	_ = w.Remove(path)
}

func resetTimer(timer *time.Timer, duration time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(duration)
}

func isRelevantEvent(event fsnotify.Event, canonicalDBPath string) bool {
	if canonicalDBPath == "" {
		return false
	}
	// 1. 严格忽略纯属性/权限变更 (Chmod)，彻底杜绝 SQLite 读操作加锁导致的递归自触发
	if event.Op&fsnotify.Chmod != 0 && event.Op&(fsnotify.Write|fsnotify.Create) == 0 {
		return false
	}
	// 2. 忽略临时回滚日志文件 (-journal, -shm)
	base := filepath.Base(event.Name)
	if strings.HasSuffix(base, "-journal") || strings.HasSuffix(base, "-shm") {
		return false
	}
	// 3. 仅当数据库主文件 (如 mmssms.db) 或预写日志 (-wal) 发生写入 (Write) 或新建 (Create) 时才视为有效修改
	dbBase := filepath.Base(canonicalDBPath)
	if base == dbBase || base == dbBase+"-wal" {
		return event.Op&(fsnotify.Write|fsnotify.Create) != 0
	}
	return false
}

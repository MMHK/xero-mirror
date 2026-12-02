package config

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const (
	// DefaultDailyCallLimit 是 XERO_DAILY_CALL_LIMIT 未設定時，每 tenant 的每日呼叫上限。
	DefaultDailyCallLimit = 1000
	// DefaultSyncJobBatchSize 是 SYNC_JOB_BATCH_SIZE 未設定時的每次 poll 上限。
	DefaultSyncJobBatchSize = 100
	// DefaultSyncJobPollIntervalMs 是 SYNC_JOB_POLL_INTERVAL 未設定時的空閒等待時間（毫秒）。
	DefaultSyncJobPollIntervalMs = 5000
	// redirectPortMin、redirectPortMax 是 localhost callback 允許的 port 範圍。
	redirectPortMin = 3000
	redirectPortMax = 9000
)

// requiredEnvNames 是啟動時必須存在的環境變數清單。
var requiredEnvNames = []string{
	"XERO_CLIENT_ID",
	"XERO_CLIENT_SECRET",
	"XERO_REDIRECT_URI",
	"XERO_WEBHOOK_KEY",
	"XERO_TOKEN_ENC_KEY",
	"MYSQL_DSN",
	"SYNC_CRON",
	"HTTP_ADDR",
}

// Config 是服務啟動所需的設定。
type Config struct {
	ClientID       string
	ClientSecret   string
	RedirectURI    string
	WebhookKey     string
	TokenEncKey    []byte // base64 解出的 32 bytes AES-256-GCM 金鑰
	MySQLDSN       string
	SyncCron       string
	HTTPAddr       string
	DailyCallLimit int
	// SyncJobBatchSize 是每次 poll 拉取的 sync_jobs 上限。
	SyncJobBatchSize int
	// SyncJobPollInterval 是佇列為空時的等待間隔。
	SyncJobPollInterval time.Duration
	// LogLevel 是全域日誌等級，由 LOG_LEVEL 解析；未設定時為 info。
	LogLevel slog.Level
	// SwaggerEnabled 控制是否啟用 Swagger 文件端點，由 SWAGGER_ENABLED 解析；預設關閉。
	SwaggerEnabled bool
	// WebDir 是靜態檔案目錄路徑，由 WEB_DIR 解析；預設為 "web"。
	WebDir string
	// ZohoAuthEnabled 控制是否啟用 Zoho Auth Gate。
	ZohoAuthEnabled bool
	// ZohoClientID 是 Zoho OAuth Client ID。
	ZohoClientID string
	// ZohoClientSecret 是 Zoho OAuth Client Secret。
	ZohoClientSecret string
	// ZohoAccountsDomain 是 Zoho Accounts domain（預設 accounts.zoho.com）。
	ZohoAccountsDomain string
	// ZohoAllowedDomains 是允許登入的 email domain 清單（逗號分隔）。
	ZohoAllowedDomains []string
	// ZohoSessionSecret 是 session cookie 簽名金鑰（32 bytes）。
	ZohoSessionSecret []byte
}

// Load 讀取並驗證設定；.env 存在才載入，不存在則直接使用環境變數。
func Load() (*Config, error) {
	if err := loadDotEnv(); err != nil {
		return nil, err
	}
	env, err := loadRequiredEnv()
	if err != nil {
		return nil, err
	}
	key, err := decodeTokenKey(env["XERO_TOKEN_ENC_KEY"])
	if err != nil {
		return nil, err
	}
	if err := validateRedirectURI(env["XERO_REDIRECT_URI"]); err != nil {
		return nil, err
	}
	if err := validateMySQLDSN(env["MYSQL_DSN"]); err != nil {
		return nil, err
	}
	opt, err := parseOptionalSettings()
	if err != nil {
		return nil, err
	}

	return &Config{
		ClientID:            env["XERO_CLIENT_ID"],
		ClientSecret:        env["XERO_CLIENT_SECRET"],
		RedirectURI:         env["XERO_REDIRECT_URI"],
		WebhookKey:          env["XERO_WEBHOOK_KEY"],
		TokenEncKey:         key,
		MySQLDSN:            env["MYSQL_DSN"],
		SyncCron:            env["SYNC_CRON"],
		HTTPAddr:            env["HTTP_ADDR"],
		DailyCallLimit:      opt.dailyCallLimit,
		SyncJobBatchSize:    opt.syncJobBatchSize,
		SyncJobPollInterval: time.Duration(opt.syncJobPollIntervalMs) * time.Millisecond,
		LogLevel:            opt.logLevel,
		SwaggerEnabled:      opt.swaggerEnabled,
		WebDir:              opt.webDir,
		ZohoAuthEnabled:     opt.zohoAuthEnabled,
		ZohoClientID:        opt.zohoClientID,
		ZohoClientSecret:    opt.zohoClientSecret,
		ZohoAccountsDomain:  opt.zohoAccountsDomain,
		ZohoAllowedDomains:  opt.zohoAllowedDomains,
		ZohoSessionSecret:   opt.zohoSessionSecret,
	}, nil
}

// loadRequiredEnv 收集必填環境變數；缺任一個即回錯（訊息帶變數名稱）。
func loadRequiredEnv() (map[string]string, error) {
	env := make(map[string]string, len(requiredEnvNames))
	for _, name := range requiredEnvNames {
		v := os.Getenv(name)
		if v == "" {
			return nil, fmt.Errorf("缺少必填環境變數 %s", name)
		}
		env[name] = v
	}
	return env, nil
}

// optionalSettings 是選用環境變數解析後的結果。
type optionalSettings struct {
	dailyCallLimit        int
	syncJobBatchSize      int
	syncJobPollIntervalMs int
	logLevel              slog.Level
	swaggerEnabled        bool
	webDir                string
	zohoAuthEnabled       bool
	zohoClientID          string
	zohoClientSecret      string
	zohoAccountsDomain    string
	zohoAllowedDomains    []string
	zohoSessionSecret     []byte
}

// parseOptionalSettings 解析選用變數；任一格式錯誤即回錯，未設定則採預設。
func parseOptionalSettings() (optionalSettings, error) {
	var s optionalSettings
	var err error
	if s.dailyCallLimit, err = parseDailyCallLimit(os.Getenv("XERO_DAILY_CALL_LIMIT")); err != nil {
		return s, err
	}
	if s.syncJobBatchSize, err = parseSyncJobBatchSize(os.Getenv("SYNC_JOB_BATCH_SIZE")); err != nil {
		return s, err
	}
	if s.syncJobPollIntervalMs, err = parseSyncJobPollInterval(os.Getenv("SYNC_JOB_POLL_INTERVAL")); err != nil {
		return s, err
	}
	if s.logLevel, err = parseLogLevel(os.Getenv("LOG_LEVEL")); err != nil {
		return s, err
	}
	if s.swaggerEnabled, err = parseSwaggerEnabled(os.Getenv("SWAGGER_ENABLED")); err != nil {
		return s, err
	}
	s.webDir = parseWebDir(os.Getenv("WEB_DIR"))
	if s.zohoAuthEnabled, err = parseZohoAuthEnabled(os.Getenv("ZOHO_AUTH_ENABLED")); err != nil {
		return s, err
	}
	if s.zohoAuthEnabled {
		s.zohoClientID = os.Getenv("ZOHO_CLIENT_ID")
		if s.zohoClientID == "" {
			return s, fmt.Errorf("ZOHO_AUTH_ENABLED=true 時必須設定 ZOHO_CLIENT_ID")
		}
		s.zohoClientSecret = os.Getenv("ZOHO_CLIENT_SECRET")
		if s.zohoClientSecret == "" {
			return s, fmt.Errorf("ZOHO_AUTH_ENABLED=true 時必須設定 ZOHO_CLIENT_SECRET")
		}
		s.zohoAccountsDomain = os.Getenv("ZOHO_ACCOUNTS_DOMAIN")
		if s.zohoAccountsDomain == "" {
			s.zohoAccountsDomain = "accounts.zoho.com"
		}
		if domains := os.Getenv("ZOHO_ALLOWED_DOMAINS"); domains != "" {
			s.zohoAllowedDomains = strings.Split(domains, ",")
			for i := range s.zohoAllowedDomains {
				s.zohoAllowedDomains[i] = strings.TrimSpace(s.zohoAllowedDomains[i])
			}
		}
		secret := os.Getenv("ZOHO_SESSION_SECRET")
		if secret == "" {
			return s, fmt.Errorf("ZOHO_AUTH_ENABLED=true 時必須設定 ZOHO_SESSION_SECRET")
		}
		if s.zohoSessionSecret, err = decodeZohoSessionSecret(secret); err != nil {
			return s, err
		}
	}
	return s, nil
}

// loadDotEnv 只在工作目錄存在 .env 時載入，正式環境可直接吃環境變數。
func loadDotEnv() error {
	if _, err := os.Stat(".env"); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("檢查 .env: %w", err)
	}
	if err := godotenv.Load(); err != nil {
		return fmt.Errorf("載入 .env: %w", err)
	}
	return nil
}

// decodeTokenKey 將 base64 金鑰解成 32 bytes；長度不符即回錯誤。
func decodeTokenKey(raw string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("XERO_TOKEN_ENC_KEY 不是合法 base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("XERO_TOKEN_ENC_KEY 必須是 32 bytes（目前 %d bytes）", len(key))
	}
	return key, nil
}

// validateRedirectURI 驗證必須是 http://localhost:{3000-9000}/callback，禁 127.0.0.1。
func validateRedirectURI(raw string) error {
	if strings.Contains(raw, "127.0.0.1") {
		return fmt.Errorf("XERO_REDIRECT_URI 不可使用 127.0.0.1（Xero 註冊不匹配），請改用 localhost")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("XERO_REDIRECT_URI 無法解析: %w", err)
	}
	if u.Scheme != "http" || !strings.EqualFold(u.Hostname(), "localhost") || u.Path != "/callback" {
		return fmt.Errorf("XERO_REDIRECT_URI 必須是 http://localhost:{port}/callback")
	}
	if u.Port() == "" {
		return fmt.Errorf("XERO_REDIRECT_URI 必須包含 port（%d-%d）", redirectPortMin, redirectPortMax)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < redirectPortMin || port > redirectPortMax {
		return fmt.Errorf("XERO_REDIRECT_URI 的 port 必須介於 %d-%d", redirectPortMin, redirectPortMax)
	}
	return nil
}

// validateMySQLDSN 檢查三項必要參數：clientFoundRows 必須關閉（webhook 去重依賴
// affected-rows 語意）、parseTime 必須為 true（時間欄位掃成 time.Time）、loc 必須為 UTC
// （sync_jobs 的 compare-and-delete 以 UTC 時間往返，時區錯位會讓 job 永遠 pending）。
// 三者皆大小寫不敏感；DSN 無 query string 時視為參數全缺，回報 parseTime 錯誤。
func validateMySQLDSN(dsn string) error {
	if strings.Contains(strings.ToLower(dsn), "clientfoundrows=true") {
		return fmt.Errorf("MYSQL_DSN 不可開啟 clientFoundRows（webhook 去重依賴 affected-rows 語意）")
	}
	params := parseDSNParams(dsn)
	if !strings.EqualFold(params["parsetime"], "true") {
		return fmt.Errorf("MYSQL_DSN 必須設定 parseTime=true（時間欄位以 time.Time 讀取）")
	}
	if !strings.EqualFold(params["loc"], "UTC") {
		return fmt.Errorf("MYSQL_DSN 的 loc 必須是 UTC（避免時間跨時區錯位）")
	}
	return nil
}

// parseDSNParams 解析 MYSQL_DSN 的 query 參數，key 轉小寫；DSN 不是 URL，故手動 split。
func parseDSNParams(dsn string) map[string]string {
	params := make(map[string]string)
	_, query, ok := strings.Cut(dsn, "?")
	if !ok {
		return params
	}
	for _, pair := range strings.Split(query, "&") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		params[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	return params
}

// parseDailyCallLimit 未設定時回預設值；有值則必須是正整數。
func parseDailyCallLimit(raw string) (int, error) {
	if raw == "" {
		return DefaultDailyCallLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("XERO_DAILY_CALL_LIMIT 必須是正整數（目前 %q）", raw)
	}
	return n, nil
}

// parseSyncJobBatchSize 未設定時回預設值；有值則必須是正整數。
func parseSyncJobBatchSize(raw string) (int, error) {
	if raw == "" {
		return DefaultSyncJobBatchSize, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("SYNC_JOB_BATCH_SIZE 必須是正整數（目前 %q）", raw)
	}
	return n, nil
}

// parseSyncJobPollInterval 未設定時回預設毫秒數；有值則必須是正整數毫秒。
func parseSyncJobPollInterval(raw string) (int, error) {
	if raw == "" {
		return DefaultSyncJobPollIntervalMs, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("SYNC_JOB_POLL_INTERVAL 必須是正整數毫秒（目前 %q）", raw)
	}
	return n, nil
}

// parseLogLevel 解析 LOG_LEVEL（大小寫不敏感、去頭尾空白）；未設定時預設 info。
func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("LOG_LEVEL 必須是 debug|info|warn|error（目前 %q）", raw)
	}
}

// parseSwaggerEnabled 解析 SWAGGER_ENABLED（大小寫不敏感）；未設定時預設關閉。
func parseSwaggerEnabled(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("SWAGGER_ENABLED 必須是 true|false（目前 %q）", raw)
	}
}

// parseWebDir 解析 WEB_DIR；未設定時預設為 "web"。
func parseWebDir(raw string) string {
	if raw == "" {
		return "web"
	}
	return raw
}

// parseZohoAuthEnabled 解析 ZOHO_AUTH_ENABLED（大小寫不敏感）；未設定時預設關閉。
func parseZohoAuthEnabled(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("ZOHO_AUTH_ENABLED 必須是 true|false（目前 %q）", raw)
	}
}

// decodeZohoSessionSecret 將 base64 金鑰解成 32 bytes；長度不符即回錯誤。
func decodeZohoSessionSecret(raw string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("ZOHO_SESSION_SECRET 不是合法 base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("ZOHO_SESSION_SECRET 必須是 32 bytes（目前 %d bytes）", len(key))
	}
	return key, nil
}

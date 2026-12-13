package config

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/unkmonster/tmd/internal/logging"
	"github.com/unkmonster/tmd/internal/path"
	"github.com/unkmonster/tmd/internal/utils"
	"gopkg.in/yaml.v3"
)

const (
	MinFileNameLen         = 50
	MaxFileNameLen         = 245
	MaxDownloadRoutine     = 100
	MaxUserFetchConcurrent = 35
)

// DefaultMaxDownloadRoutine 返回默认的最大下载并发数
// 基于 CPU 核心数计算，但不超过 50
func DefaultMaxDownloadRoutine() int {
	return min(50, runtime.GOMAXPROCS(0)*10)
}

// DefaultMaxUserFetchConcurrent 返回默认的 UserMedia 抓取并发数
func DefaultMaxUserFetchConcurrent() int {
	return 3
}

type Cookie struct {
	AuthToken string `yaml:"auth_token"`
	Ct0       string `yaml:"ct0"`
}

type Config struct {
	RootPath               string `yaml:"root_path"`
	Cookie                 Cookie `yaml:"cookie"`
	MaxDownloadRoutine     int    `yaml:"max_download_routine"`
	MaxUserFetchConcurrent int    `yaml:"max_user_fetch_concurrent"`
	MaxFileNameLen         int    `yaml:"max_file_name_len"`
	ProxyURL               string `yaml:"proxy_url"`
	APIKey                 string `yaml:"api_key"`
	BindAddress            string `yaml:"bind_address"`
}

// EffectiveMaxDownloadRoutine 返回生效的最大下载并发数（0 值回退到默认值）。
func (c *Config) EffectiveMaxDownloadRoutine() int {
	if c != nil && c.MaxDownloadRoutine > 0 {
		return c.MaxDownloadRoutine
	}
	return DefaultMaxDownloadRoutine()
}

// EffectiveMaxUserFetchConcurrent 返回生效的 UserMedia 抓取并发数（0 值回退到默认值）。
func (c *Config) EffectiveMaxUserFetchConcurrent() int {
	if c != nil && c.MaxUserFetchConcurrent > 0 {
		return c.MaxUserFetchConcurrent
	}
	return DefaultMaxUserFetchConcurrent()
}

// EffectiveMaxFileNameLen 返回生效的文件名最大长度（0 值回退到默认值）。
func (c *Config) EffectiveMaxFileNameLen() int {
	if c != nil && c.MaxFileNameLen > 0 {
		return c.MaxFileNameLen
	}
	return utils.DefaultMaxFileNameLen
}
type BotConfig struct {
	Telegram *TelegramBotConfig `yaml:"telegram,omitempty"`
	Discord  *DiscordBotConfig  `yaml:"discord,omitempty"`
	Gotify   *GotifyBotConfig   `yaml:"gotify,omitempty"`
	Pushover *PushoverBotConfig `yaml:"pushover,omitempty"`
	WeChat   *WeChatBotConfig   `yaml:"wechat,omitempty"`
	Feishu   *FeishuBotConfig   `yaml:"feishu,omitempty"`
}
type TelegramBotConfig struct {
	Token        string  `yaml:"token"`
	AllowedUsers []int64 `yaml:"allowed_users"`
}
type DiscordBotConfig struct {
	Token        string   `yaml:"token"`
	AllowedUsers []string `yaml:"allowed_users"`
}
type GotifyBotConfig struct {
	ServerURL string `yaml:"server_url"`
	Token     string `yaml:"token"`
	Priority  int    `yaml:"priority,omitempty"`
}
type PushoverBotConfig struct {
	User   string `yaml:"user"`
	Token  string `yaml:"token"`
	Device string `yaml:"device,omitempty"`
	Sound  string `yaml:"sound,omitempty"`
}
type WeChatBotConfig struct {
	CredentialPath string   `yaml:"credential_path"`
	AllowedUsers   []string `yaml:"allowed_users"`
}
type FeishuBotConfig struct {
	AppID        string   `yaml:"app_id"`
	AppSecret    string   `yaml:"app_secret"`
	VerifyToken  string   `yaml:"verify_token"`
	EncryptKey   string   `yaml:"encrypt_key,omitempty"`
	AllowedUsers []string `yaml:"allowed_users"`
	CallbackPath string   `yaml:"callback_path,omitempty"`
}

// FieldDef 字段定义，包含 getter/setter 实现双向绑定
type FieldDef struct {
	Name     string                      // 字段名（用于日志和状态显示）
	EnvName  string                      // 环境变量名（用于支持环境变量覆盖配置）
	Prompt   string                      // 提示文本
	Default  string                      // 默认值（新配置或零值时使用）
	Required bool                        // 是否为必填配置项
	Getter   func(*Config) string        // 获取当前值
	Setter   func(*Config, string) error // 设置值并验证
}

type StartupLoadResult struct {
	Config          *Config
	UsedEnvFallback bool
	EnvApplied      bool
	Prompted        bool
}

func GetFieldDefs() []FieldDef {
	return []FieldDef{
		{
			Name:     "root_path",
			EnvName:  "TMD_ROOT_PATH",
			Prompt:   "enter storage dir",
			Default:  "",
			Required: true,
			Getter:   func(c *Config) string { return c.RootPath },
			Setter: func(c *Config, v string) error {
				absPath, err := normalizeRootPath(v)
				if err != nil {
					return err
				}
				c.RootPath = absPath
				return nil
			},
		},
		{
			Name:     "auth_token",
			EnvName:  "TMD_AUTH_TOKEN",
			Prompt:   "enter auth_token",
			Default:  "",
			Required: true,
			Getter:   func(c *Config) string { return c.Cookie.AuthToken },
			Setter:   func(c *Config, v string) error { c.Cookie.AuthToken = v; return nil },
		},
		{
			Name:     "ct0",
			EnvName:  "TMD_CT0",
			Prompt:   "enter ct0",
			Default:  "",
			Required: true,
			Getter:   func(c *Config) string { return c.Cookie.Ct0 },
			Setter:   func(c *Config, v string) error { c.Cookie.Ct0 = v; return nil },
		},
		{
			Name:    "max_download_routine",
			EnvName: "TMD_MAX_DOWNLOAD_ROUTINE",
			Prompt:  "enter max download routine",
			Default: strconv.Itoa(DefaultMaxDownloadRoutine()),
			Getter: func(c *Config) string {
				return strconv.Itoa(c.EffectiveMaxDownloadRoutine())
			},
			Setter: func(c *Config, v string) error {
				n, err := parseIntWithDefault(v, DefaultMaxDownloadRoutine())
				if err != nil {
					return fmt.Errorf("invalid number: %w", err)
				}
				if n < 1 {
					return fmt.Errorf("must be at least 1")
				}
				if n > MaxDownloadRoutine {
					return fmt.Errorf("must not exceed %d", MaxDownloadRoutine)
				}
				c.MaxDownloadRoutine = n
				return nil
			},
		},
		{
			Name:    "max_user_fetch_concurrent",
			EnvName: "TMD_MAX_USER_FETCH_CONCURRENT",
			Prompt:  "enter max user media fetch concurrent",
			Default: strconv.Itoa(DefaultMaxUserFetchConcurrent()),
			Getter: func(c *Config) string {
				return strconv.Itoa(c.EffectiveMaxUserFetchConcurrent())
			},
			Setter: func(c *Config, v string) error {
				n, err := parseIntWithDefault(v, DefaultMaxUserFetchConcurrent())
				if err != nil {
					return fmt.Errorf("invalid number: %w", err)
				}
				if n < 0 {
					return fmt.Errorf("must not be negative")
				}
				if n > MaxUserFetchConcurrent {
					return fmt.Errorf("must not exceed %d", MaxUserFetchConcurrent)
				}
				// 0 表示使用默认值，与 YAML 中 0=默认 的语义保持一致。
				c.MaxUserFetchConcurrent = n
				return nil
			},
		},
		{
			Name:    "max_file_name_len",
			EnvName: "TMD_MAX_FILE_NAME_LEN",
			Prompt:  fmt.Sprintf("enter max file name length (%d-%d)", MinFileNameLen, MaxFileNameLen),
			Default: strconv.Itoa(utils.DefaultMaxFileNameLen),
			Getter: func(c *Config) string {
				return strconv.Itoa(c.EffectiveMaxFileNameLen())
			},
			Setter: func(c *Config, v string) error {
				n, err := parseIntWithDefault(v, utils.DefaultMaxFileNameLen)
				if err != nil {
					return fmt.Errorf("invalid number: %w", err)
				}
				c.MaxFileNameLen = min(max(n, MinFileNameLen), MaxFileNameLen)
				return nil
			},
		},
		{
			Name:    "proxy_url",
			EnvName: "TMD_PROXY_URL",
			Prompt:  "enter proxy url (e.g., http://127.0.0.1:7897, leave empty for system proxy)",
			Default: "",
			Getter:  func(c *Config) string { return c.ProxyURL },
			Setter: func(c *Config, v string) error {
				proxyURL, err := normalizeProxyURL(v)
				if err != nil {
					return err
				}
				c.ProxyURL = proxyURL
				return nil
			},
		},
		{
			Name:    "api_key",
			EnvName: "TMD_API_KEY",
			Prompt:  "enter API key for HTTP auth (leave empty to disable)",
			Default: "",
			Getter:  func(c *Config) string { return c.APIKey },
			Setter: func(c *Config, v string) error {
				v = strings.TrimSpace(v)
				if v != "" && len(v) < 8 {
					return fmt.Errorf("api_key must be at least 8 characters when set")
				}
				c.APIKey = v
				return nil
			},
		},
	}
}

func normalizeProxyURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		return "", fmt.Errorf("invalid proxy URL %q: missing scheme or host", proxyURLForError(raw))
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid proxy URL %q: malformed URL", proxyURLForError(raw))
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid proxy URL %q: missing scheme or host", proxyURLForError(raw))
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "socks5", "socks5h":
		return parsed.String(), nil
	default:
		return "", fmt.Errorf("invalid proxy URL %q: unsupported scheme %q", proxyURLForError(raw), parsed.Scheme)
	}
}

func proxyURLForError(raw string) string {
	if strings.Contains(raw, "@") {
		candidate := raw
		const placeholderScheme = "proxy://"
		if !strings.Contains(candidate, "://") {
			candidate = placeholderScheme + candidate
		}
		return strings.TrimPrefix(logging.SanitizeURL(candidate), placeholderScheme)
	}
	return logging.RedactSensitiveText(raw)
}

func normalizeRootPathValue(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("storage dir cannot be empty")
	}
	return path.NormalizeRoot(raw)
}

func normalizeRootPath(raw string) (string, error) {
	absPath, err := normalizeRootPathValue(raw)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(absPath, 0755); err != nil {
		return "", err
	}
	return absPath, nil
}

func HasEnvOverrides() bool {
	for _, field := range GetFieldDefs() {
		if strings.TrimSpace(os.Getenv(field.EnvName)) != "" {
			return true
		}
	}
	return false
}

func ApplyEnv(conf *Config) (bool, error) {
	if conf == nil {
		return false, fmt.Errorf("config is nil")
	}

	next := *conf
	applied := false
	for _, field := range GetFieldDefs() {
		rawValue := strings.TrimSpace(os.Getenv(field.EnvName))
		if rawValue == "" {
			continue
		}
		if err := field.Setter(&next, rawValue); err != nil {
			return false, fmt.Errorf("invalid %s: %w", field.EnvName, err)
		}
		applied = true
	}
	if applied {
		*conf = next
	}
	return applied, nil
}

// GetFieldValue 获取字段当前值（通过 FieldDef.Getter）
func GetFieldValue(conf *Config, field FieldDef) string {
	if field.Getter != nil {
		val := field.Getter(conf)
		if val == "" {
			return field.Default
		}
		return val
	}
	return field.Default
}

// parseIntWithDefault 解析整数，空值返回默认值
func parseIntWithDefault(input string, defaultVal int) (int, error) {
	v := strings.TrimSpace(input)
	if v == "" {
		return defaultVal, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func ReadConf(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	conf, err := ParseConfYAML(data)
	if err != nil {
		return nil, err
	}
	if conf.RootPath != "" {
		if err := os.MkdirAll(conf.RootPath, 0755); err != nil {
			return nil, fmt.Errorf("invalid root_path: %w", err)
		}
	}
	return conf, nil
}

func WriteConf(path string, conf *Config) error {
	data, err := MarshalConf(conf)
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(path, data, 0600)
}

func ParseConfYAML(data []byte) (*Config, error) {
	var result Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&result); err != nil {
		if err == io.EOF {
			return &Config{}, nil
		}
		return nil, err
	}
	if err := NormalizeLoadedConf(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func MarshalConf(conf *Config) ([]byte, error) {
	if conf == nil {
		return nil, fmt.Errorf("config is nil")
	}

	next := *conf
	if err := NormalizeLoadedConf(&next); err != nil {
		return nil, err
	}
	return yaml.Marshal(&next)
}

func NormalizeLoadedConf(conf *Config) error {
	if conf == nil {
		return fmt.Errorf("config is nil")
	}

	conf.RootPath = strings.TrimSpace(conf.RootPath)
	if conf.RootPath != "" {
		absPath, err := normalizeRootPathValue(conf.RootPath)
		if err != nil {
			return fmt.Errorf("invalid root_path: %w", err)
		}
		conf.RootPath = absPath
	}

	proxyURL, err := normalizeProxyURL(conf.ProxyURL)
	if err != nil {
		return fmt.Errorf("invalid proxy_url: %w", err)
	}
	conf.ProxyURL = proxyURL

	// 规范化 MaxDownloadRoutine：0 表示"使用默认值"；负数归零；超大值截断到上限
	conf.MaxDownloadRoutine = normalizeInt(conf.MaxDownloadRoutine, 0, 0, MaxDownloadRoutine)

	// 规范化 MaxUserFetchConcurrent：0 表示"使用默认值"；负数归零；超大值截断到上限
	conf.MaxUserFetchConcurrent = normalizeInt(conf.MaxUserFetchConcurrent, 0, 0, MaxUserFetchConcurrent)

	// 规范化 MaxFileNameLen：0 表示"使用默认值"；负数归零；低于下限或高于上限时截断
	conf.MaxFileNameLen = normalizeInt(conf.MaxFileNameLen, 0, MinFileNameLen, MaxFileNameLen)
	conf.APIKey = strings.TrimSpace(conf.APIKey)
	conf.BindAddress = strings.TrimSpace(conf.BindAddress)

	return nil
}

// normalizeInt 规范化整数字段：负数归零；正值超出 [lo, hi] 时截断；0 保留（表示"使用默认值"）。
func normalizeInt(val, zeroReplacement, lo, hi int) int {
	if val < 0 {
		return zeroReplacement
	}
	if val > 0 && val < lo {
		return lo
	}
	if val > hi {
		return hi
	}
	return val
}

func Validate(conf *Config) error {
	if conf == nil {
		return fmt.Errorf("config is nil")
	}
	if strings.TrimSpace(conf.RootPath) == "" {
		return fmt.Errorf("root_path is required; set it in conf.yaml or TMD_ROOT_PATH")
	}
	return nil
}

// PromptConfig 交互式配置（参考 tmd-2.4.4 简化实现）
func PromptConfig(saveto string) (*Config, error) {
	conf := &Config{}
	scan := bufio.NewScanner(os.Stdin)

	for _, field := range GetFieldDefs() {
		fmt.Fprintf(os.Stderr, "%s [%s]: ", field.Prompt, field.Default)
		if !scan.Scan() {
			if err := scan.Err(); err != nil {
				return nil, fmt.Errorf("failed to read input for %s: %w", field.Name, err)
			}
			return nil, fmt.Errorf("unexpected EOF while reading %s", field.Name)
		}
		input := scan.Text()

		if err := field.Setter(conf, input); err != nil {
			return nil, fmt.Errorf("failed to set %s: %w", field.Name, err)
		}
	}

	if _, err := CreateBackup(saveto); err != nil {
		log.Warnf("[config] Failed to backup config: %v", err)
	}

	return conf, WriteConf(saveto, conf)
}

func LoadStartupConfig(path string, prompt bool, stderr io.Writer) (*StartupLoadResult, error) {
	return loadStartupConfig(path, prompt, stderr, PromptConfig)
}

func loadStartupConfig(path string, prompt bool, stderr io.Writer, promptFn func(string) (*Config, error)) (*StartupLoadResult, error) {
	result := &StartupLoadResult{}

	conf, err := ReadConf(path)
	if os.IsNotExist(err) {
		if prompt || !HasEnvOverrides() {
			if stderr != nil {
				_, _ = io.WriteString(stderr, "Config file not found, creating new configuration...\n")
			}
			conf, err = promptFn(path)
			if err != nil {
				return nil, err
			}
			result.Prompted = true
		} else {
			conf = &Config{}
			result.UsedEnvFallback = true
		}
	} else if err != nil {
		return nil, err
	} else if prompt {
		conf, err = promptFn(path)
		if err != nil {
			return nil, err
		}
		result.Prompted = true
	}

	if !prompt {
		applied, err := ApplyEnv(conf)
		if err != nil {
			return nil, err
		}

		result.EnvApplied = applied
	}

	result.Config = conf
	return result, nil
}

// LoadBotConfig 从 YAML 文件加载 Bot 配置（使用 KnownFields 校验未知字段）
func LoadBotConfig(path string) (*BotConfig, error) {
	conf := &BotConfig{}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(conf); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	return conf, nil
}

func ReadAdditionalCookies(path string) ([]*Cookie, error) {
	res := []*Cookie{}
	err := readYAMLFile(path, &res)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func WriteAdditionalCookies(path string, cookies []*Cookie) error {
	return writeYAMLFile(path, cookies)
}

func readYAMLFile(path string, out interface{}) error {
	file, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, out)
}

func writeYAMLFile(path string, in interface{}) error {
	data, err := yaml.Marshal(in)
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(path, data, 0600)
}

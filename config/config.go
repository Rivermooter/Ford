// Package config 读 Ford 的 YAML 配置。
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 是整个 Ford 的配置。
type Config struct {
	Listen     string    `yaml:"listen"`      // 默认 127.0.0.1:8765
	DB         string    `yaml:"db"`          // 默认 ford.db
	Files      string    `yaml:"files"`       // 文件目录，默认 files
	ReplayDays int       `yaml:"replay_days"` // 补推保留几天，默认 7
	KeepDays   int       `yaml:"keep_days"`   // 消息和文件保留几天，默认 30；填 -1 表示一直留
	MaxFileMB  int       `yaml:"max_file_mb"` // 单个文件上限，默认 100
	Adapters   []Adapter `yaml:"adapters"`
	Bots       []Bot     `yaml:"bots"`

	dir string
}

// Adapter 是一个接入端：独立的小程序，装在哪台机器都行，用 WebSocket 连 Ford 的 /v1/adapter。
// 它把平台消息推给 Ford，再替 Ford 把消息发回平台。
type Adapter struct {
	Name     string   `yaml:"name"`
	TokenEnv string   `yaml:"token_env"`
	Platform string   `yaml:"platform"` // qq、wechat、discord……
	Accounts []string `yaml:"accounts"` // 它可以管的号，名字由你定，bot 发消息时填这个
}

// Bot 是一个连到 Ford 的 Warden。
type Bot struct {
	Name     string  `yaml:"name"`
	TokenEnv string  `yaml:"token_env"`
	Routes   []Route `yaml:"routes"`
}

// Route 决定这个 bot 收哪些消息、能往哪里发。
//
// Accounts 为空表示所有号；Parents 为空表示不看上一层空间；Chats 为空表示这些号的所有聊天。
// Chats 的写法：group:123456、private:10001、channel:*、thread:*、*。
// Parents 写 chat_parent 的值，比如只收某个 Discord 服务器：parents: ["613425648685547541"]。
type Route struct {
	Platform string   `yaml:"platform"` // 默认所有平台
	Accounts []string `yaml:"accounts"`
	Parents  []string `yaml:"parents"`
	Chats    []string `yaml:"chats"`
}

// Load 读配置文件并补默认值。
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	c.dir = filepath.Dir(abs)
	c.Defaults()
	return &c, c.Validate()
}

// Defaults 补默认值。
func (c *Config) Defaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8765"
	}
	if c.DB == "" {
		c.DB = "ford.db"
	}
	if c.Files == "" {
		c.Files = "files"
	}
	if c.ReplayDays == 0 {
		c.ReplayDays = 7
	}
	if c.KeepDays == 0 {
		c.KeepDays = 30
	}
	if c.MaxFileMB <= 0 {
		c.MaxFileMB = 100
	}
}

// Path 把相对路径换成相对配置文件所在目录的路径。
func (c *Config) Path(p string) string {
	if p == "" || filepath.IsAbs(p) || c.dir == "" {
		return p
	}
	return filepath.Join(c.dir, p)
}

// Validate 检查配置有没有写错。
func (c *Config) Validate() error {
	var errs []error
	accounts := map[string]bool{} // platform/account
	tokens := map[string]string{}
	anames := map[string]bool{}
	for _, a := range c.Adapters {
		switch {
		case a.Name == "":
			errs = append(errs, errors.New("adapters: 每个接入端都要写 name"))
		case anames[a.Name]:
			errs = append(errs, fmt.Errorf("adapters: name %q 重复", a.Name))
		}
		anames[a.Name] = true
		if a.TokenEnv == "" {
			errs = append(errs, fmt.Errorf("接入端 %s: 要写 token_env", a.Name))
		} else {
			tokens[a.TokenEnv] = "接入端 " + a.Name
		}
		if a.Platform == "" || len(a.Accounts) == 0 {
			errs = append(errs, fmt.Errorf("接入端 %s: 要写 platform 和 accounts", a.Name))
		}
		for _, acc := range a.Accounts {
			key := a.Platform + "/" + acc
			if accounts[key] {
				errs = append(errs, fmt.Errorf("接入端 %s: %s 号 %q 已经归别的接入端管了", a.Name, a.Platform, acc))
			}
			accounts[key] = true
		}
	}
	names := map[string]bool{}
	for _, b := range c.Bots {
		switch {
		case b.Name == "":
			errs = append(errs, errors.New("bots: 每个 bot 都要写 name"))
		case names[b.Name]:
			errs = append(errs, fmt.Errorf("bots: name %q 重复", b.Name))
		}
		names[b.Name] = true
		if strings.Contains(b.Name, ":") {
			errs = append(errs, fmt.Errorf("bot %s: name 里不能有冒号", b.Name))
		}
		if b.TokenEnv == "" {
			errs = append(errs, fmt.Errorf("bot %s: 要写 token_env", b.Name))
		} else if other, dup := tokens[b.TokenEnv]; dup {
			errs = append(errs, fmt.Errorf("bot %s 和%s用了同一个 token_env", b.Name, other))
		}
		for _, r := range b.Routes {
			for _, a := range r.Accounts {
				if len(c.Adapters) > 0 && !hasAccount(accounts, r.Platform, a) {
					errs = append(errs, fmt.Errorf("bot %s: 路由里的号 %q 没有哪个接入端管", b.Name, a))
				}
			}
			for _, ch := range r.Chats {
				if _, _, err := ParseChat(ch); err != nil {
					errs = append(errs, fmt.Errorf("bot %s: %w", b.Name, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

func hasAccount(accounts map[string]bool, platform, account string) bool {
	for key := range accounts {
		p, a, _ := strings.Cut(key, "/")
		if a == account && (platform == "" || platform == p) {
			return true
		}
	}
	return false
}

// ParseChat 解析 group:123、private:*、* 这样的写法，返回聊天类型和 id（* 表示任意）。
func ParseChat(s string) (chatType, chatID string, err error) {
	if s == "*" {
		return "*", "*", nil
	}
	t, id, ok := strings.Cut(s, ":")
	if !ok || id == "" {
		return "", "", fmt.Errorf("聊天 %q 的写法不对，应该像 group:123456 或 private:*", s)
	}
	switch t {
	case "group", "private", "channel", "thread":
	default:
		return "", "", fmt.Errorf("聊天 %q 的类型只能是 group、private、channel 或 thread", s)
	}
	return t, id, nil
}

// Token 从环境变量取 token。
func Token(env string) (string, error) {
	if env == "" {
		return "", nil
	}
	v := strings.TrimSpace(os.Getenv(env))
	if v == "" {
		return "", fmt.Errorf("环境变量 %s 没有设置", env)
	}
	return v, nil
}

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
	Listen     string   `yaml:"listen"`      // 默认 127.0.0.1:8765
	DB         string   `yaml:"db"`          // 默认 ford.db
	Files      string   `yaml:"files"`       // 文件目录，默认 files
	ReplayDays int      `yaml:"replay_days"` // 补推保留几天，默认 7
	KeepDays   int      `yaml:"keep_days"`   // 消息和文件保留几天，默认 30；填 -1 表示一直留
	MaxFileMB  int      `yaml:"max_file_mb"` // 单个文件上限，默认 100
	OneBot     []OneBot `yaml:"onebot"`
	Bots       []Bot    `yaml:"bots"`

	dir string
}

// OneBot 是一个 QQ 号：NapCat、Lagrange 等 OneBot v11 实现用反向 WebSocket 连上来。
type OneBot struct {
	Account  string `yaml:"account"`   // Rune 里这个号的名字，如 qq-main
	SelfID   string `yaml:"self_id"`   // 可选：QQ 号，连上来的号不对就拒绝
	Path     string `yaml:"path"`      // 反向 WebSocket 路径，默认 /onebot/<account>
	TokenEnv string `yaml:"token_env"` // 可选：access_token 所在的环境变量
	// AllowLocalFiles 允许读 OneBot 给的 file:// 本地路径（Ford 和 NapCat 在同一台机器、共享目录时才有用）。
	AllowLocalFiles bool `yaml:"allow_local_files"`
}

// Bot 是一个连到 Ford 的 Warden。
type Bot struct {
	Name     string  `yaml:"name"`
	TokenEnv string  `yaml:"token_env"`
	Routes   []Route `yaml:"routes"`
}

// Route 决定这个 bot 收哪些消息、能往哪里发。
//
// Accounts 为空表示所有号；Chats 为空表示这些号的所有聊天。
// Chats 的写法：group:123456、private:10001、group:*、private:*、*。
type Route struct {
	Platform string   `yaml:"platform"` // 默认所有平台
	Accounts []string `yaml:"accounts"`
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
	for i := range c.OneBot {
		if c.OneBot[i].Path == "" {
			c.OneBot[i].Path = "/onebot/" + c.OneBot[i].Account
		}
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
	accounts := map[string]bool{}
	paths := map[string]bool{}
	for _, o := range c.OneBot {
		switch {
		case o.Account == "":
			errs = append(errs, errors.New("onebot: 每个号都要写 account"))
		case accounts[o.Account]:
			errs = append(errs, fmt.Errorf("onebot: account %q 重复", o.Account))
		}
		accounts[o.Account] = true
		if !strings.HasPrefix(o.Path, "/") || strings.HasPrefix(o.Path, "/v1/") {
			errs = append(errs, fmt.Errorf("onebot %s: path %q 要以 / 开头，且不能在 /v1/ 下", o.Account, o.Path))
		}
		if paths[o.Path] {
			errs = append(errs, fmt.Errorf("onebot %s: path %q 重复", o.Account, o.Path))
		}
		paths[o.Path] = true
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
		if b.TokenEnv == "" {
			errs = append(errs, fmt.Errorf("bot %s: 要写 token_env", b.Name))
		}
		for _, r := range b.Routes {
			for _, a := range r.Accounts {
				if len(c.OneBot) > 0 && !accounts[a] {
					errs = append(errs, fmt.Errorf("bot %s: 路由里的号 %q 没有配置", b.Name, a))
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
	case "group", "private", "channel":
	default:
		return "", "", fmt.Errorf("聊天 %q 的类型只能是 group、private 或 channel", s)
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

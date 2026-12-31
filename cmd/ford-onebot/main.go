// ford-onebot 是 QQ 的接入端：一头等 NapCat、Lagrange 等 OneBot v11 实现用反向 WebSocket 连上来，
// 一头用 WebSocket 连 Ford 的 /v1/adapter。可以和 Ford 装在同一台机器，也可以装在别处。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/adapter"
	"github.com/Rivermooter/Ford/config"
	"github.com/Rivermooter/Ford/onebot"
)

// Config 是 ford-onebot 的配置。
type Config struct {
	Ford struct {
		URL      string `yaml:"url"`       // 默认 ws://127.0.0.1:8765/v1/adapter
		TokenEnv string `yaml:"token_env"` // 和 Ford 配置里这个接入端的 token_env 指向同一个值
	} `yaml:"ford"`
	Listen    string    `yaml:"listen"`      // 等 OneBot 连上来的地址，默认 127.0.0.1:8766
	MaxFileMB int       `yaml:"max_file_mb"` // 单个媒体上限，默认 100
	Accounts  []Account `yaml:"accounts"`
}

// Account 是一个 QQ 号。
type Account struct {
	Account         string `yaml:"account"`   // 在 Rune 里这个号叫什么，要在 Ford 配置里这个接入端的 accounts 里
	SelfID          string `yaml:"self_id"`   // 可选：机器人的 QQ 号，连上来的号不对就拒绝
	Path            string `yaml:"path"`      // 默认 /onebot/<account>
	TokenEnv        string `yaml:"token_env"` // 可选：和 OneBot 那边设的 access_token 一样
	AllowLocalFiles bool   `yaml:"allow_local_files"`
}

func load(path string) (*Config, error) {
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
	if c.Ford.URL == "" {
		c.Ford.URL = "ws://127.0.0.1:8765/v1/adapter"
	}
	if c.Ford.TokenEnv == "" {
		return nil, errors.New("ford.token_env 要填")
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8766"
	}
	if c.MaxFileMB <= 0 {
		c.MaxFileMB = 100
	}
	if len(c.Accounts) == 0 {
		return nil, errors.New("accounts 至少要有一个 QQ 号")
	}
	seen := map[string]bool{}
	paths := map[string]bool{}
	for i := range c.Accounts {
		a := &c.Accounts[i]
		if a.Account == "" {
			return nil, fmt.Errorf("第 %d 个号没写 account", i+1)
		}
		if seen[a.Account] {
			return nil, fmt.Errorf("号 %s 写了两次", a.Account)
		}
		seen[a.Account] = true
		if a.Path == "" {
			a.Path = "/onebot/" + a.Account
		}
		if paths[a.Path] {
			return nil, fmt.Errorf("路径 %s 用了两次", a.Path)
		}
		paths[a.Path] = true
	}
	return &c, nil
}

func main() {
	cfgPath := flag.String("config", "onebot.yaml", "配置文件")
	verbose := flag.Bool("v", false, "打印调试日志")
	flag.Parse()
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)
	if err := run(*cfgPath, logger); err != nil {
		fmt.Fprintln(os.Stderr, "ford-onebot:", err)
		os.Exit(1)
	}
}

// mux 按号把 Ford 要发的消息分给对应的 QQ 号。
type mux map[string]*onebot.Adapter

func (m mux) Send(ctx context.Context, p runeproto.SendMessageParams) (string, error) {
	a := m[p.Account]
	if a == nil {
		return "", runeproto.Errorf(runeproto.CodeNotFound, "这个接入端没有号 %q", p.Account)
	}
	return a.Send(ctx, p)
}

func run(cfgPath string, logger *slog.Logger) error {
	cfg, err := load(cfgPath)
	if err != nil {
		return err
	}
	fordTok, err := config.Token(cfg.Ford.TokenEnv)
	if err != nil {
		return err
	}
	var names []string
	for _, a := range cfg.Accounts {
		names = append(names, a.Account)
	}
	senders := mux{}
	client := &adapter.Client{URL: cfg.Ford.URL, Token: fordTok, Platform: onebot.Platform,
		Accounts: names, Sender: senders, Logger: logger}

	h := http.NewServeMux()
	for _, a := range cfg.Accounts {
		tok, err := config.Token(a.TokenEnv)
		if err != nil {
			return fmt.Errorf("号 %s: %w", a.Account, err)
		}
		if tok == "" && !isLoopback(cfg.Listen) {
			logger.Warn("OneBot 没设 access_token，又不是只监听本机；任何人都能冒充这个 QQ 号连上来", "account", a.Account)
		}
		ad := &onebot.Adapter{
			Account: a.Account, SelfID: a.SelfID, Token: tok, Logger: logger,
			Conv: &onebot.Converter{Account: a.Account, SelfID: a.SelfID, Upload: client.Upload,
				MaxSize: int64(cfg.MaxFileMB) << 20, AllowLocal: a.AllowLocalFiles},
			Push: func(ctx context.Context, m runeproto.Message) error {
				_, err := client.Push(ctx, m)
				return err
			},
			Download: client.Download,
		}
		senders[a.Account] = ad
		h.Handle(a.Path, ad)
		logger.Info("等 QQ 号连上来", "account", a.Account, "path", a.Path)
	}
	h.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 2)
	go func() { errc <- client.Run(ctx) }()
	srv := &http.Server{Addr: cfg.Listen, Handler: h, ReadHeaderTimeout: 15 * time.Second}
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("ford-onebot 已启动", "listen", cfg.Listen, "ford", cfg.Ford.URL, "accounts", names)

	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// ford 是 Rivermooter 的消息中转平台：一头用 OneBot 接 QQ，一头用 Rune 协议接 bot。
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
	"syscall"
	"time"

	"github.com/Rivermooter/Ford/config"
	"github.com/Rivermooter/Ford/files"
	"github.com/Rivermooter/Ford/hub"
	"github.com/Rivermooter/Ford/onebot"
	"github.com/Rivermooter/Ford/store"
)

func main() {
	cfgPath := flag.String("config", "ford.yaml", "配置文件")
	listen := flag.String("listen", "", "监听地址，覆盖配置文件里的 listen")
	verbose := flag.Bool("v", false, "打印调试日志")
	flag.Parse()

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	if err := run(*cfgPath, *listen, logger); err != nil {
		fmt.Fprintln(os.Stderr, "ford:", err)
		os.Exit(1)
	}
}

func run(cfgPath, listen string, logger *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if listen != "" {
		cfg.Listen = listen
	}
	st, err := store.Open(cfg.Path(cfg.DB))
	if err != nil {
		return err
	}
	defer st.Close()

	fd := &files.Dir{Root: cfg.Path(cfg.Files), Store: st, MaxSize: int64(cfg.MaxFileMB) << 20}
	if err := os.MkdirAll(fd.Root, 0o755); err != nil {
		return err
	}
	h, err := hub.New(cfg, st, fd, logger)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle("/", h.Handler())
	for _, o := range cfg.OneBot {
		tok, err := config.Token(o.TokenEnv)
		if err != nil {
			return fmt.Errorf("onebot %s: %w", o.Account, err)
		}
		if tok == "" && !isLoopback(cfg.Listen) {
			logger.Warn("OneBot 没设 access_token，又不是只监听本机；任何人都能冒充这个 QQ 号连上来", "account", o.Account)
		}
		mux.Handle(o.Path, &onebot.Adapter{
			Account: o.Account, SelfID: o.SelfID, Token: tok, Hub: h, Logger: logger,
			Conv: &onebot.Converter{Account: o.Account, SelfID: o.SelfID, Files: fd, Store: st, AllowLocal: o.AllowLocalFiles},
		})
		logger.Info("等 QQ 号连上来", "account", o.Account, "path", o.Path)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	keep := time.Duration(cfg.KeepDays) * 24 * time.Hour
	if cfg.KeepDays < 0 {
		keep = 0
	}
	go h.Prune(ctx, time.Duration(cfg.ReplayDays)*24*time.Hour, keep, os.Remove)

	srv := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 15 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	logger.Info("ford 已启动", "listen", cfg.Listen, "bots", len(cfg.Bots), "qq", len(cfg.OneBot))

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logger.Info("正在退出")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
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

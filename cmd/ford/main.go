// ford 是 Rivermooter 的消息中转平台：一头等各平台的接入端（如 Ford-QQ 的 ford-qq）连上来，
// 一头用 Rune 协议接 bot。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Rivermooter/Ford/config"
	"github.com/Rivermooter/Ford/files"
	"github.com/Rivermooter/Ford/hub"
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
	for _, a := range cfg.Adapters {
		logger.Info("等接入端连上来", "adapter", a.Name, "platform", a.Platform, "accounts", a.Accounts)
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
	logger.Info("ford 已启动", "listen", cfg.Listen, "bots", len(cfg.Bots), "adapters", len(cfg.Adapters))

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

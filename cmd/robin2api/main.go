package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vilk/robin2api/internal/banner"
	"github.com/vilk/robin2api/internal/cli"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/gateway"
	"github.com/vilk/robin2api/internal/logging"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[robin2api] ")

	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Printf("robin2api v%s (pure Go stdlib, author: VILK)\n", gateway.Version)
			return
		case "help", "--help", "-h":
			printUsage()
			return
		case "login":
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if err := cli.RunLogin(ctx, args[1:], os.Stdin, os.Stdout); err != nil {
				log.Printf("login error: %v", err)
				os.Exit(1)
			}
			return
		case "status":
			runStatus(args[1:])
			return
		case "serve":
			args = args[1:]
		}
	}

	if err := runServe(args); err != nil {
		log.Printf("fatal startup error: %v", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`Robin2API - Pure Go Native HTTP/2 Gemini Gateway (Author: VILK)

Usage:
  robin2api [serve] [flags]    Start HTTP/2 gateway and Lunar Motel Admin UI
  robin2api login [flags]      Interactive / remote Google OAuth PKCE sign-in
  robin2api status [flags]     Display persisted account pool and settings summary
  robin2api version            Print version information

Server Flags:
  --host string       Bind address (default 127.0.0.1, env ROBIN_HOST)
  --port int          Listen port (default 8787, env ROBIN_PORT)
  --data-dir string   State directory (default ./data, env ROBIN_DATA_DIR)
  --proxy string      Outbound proxy URL http/https/socks5 (env ROBIN_PROXY)`)
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	dataDir := fs.String("data-dir", envStr("ROBIN_DATA_DIR", "./data"), "State directory")
	_ = fs.Parse(args)

	st, err := store.Open(*dataDir, "")
	if err != nil {
		log.Printf("failed to read store: %v", err)
		os.Exit(1)
	}
	cfg := st.Settings()
	accs := st.PublicAccounts()
	keys := st.ListAPIKeys()
	fmt.Printf("Robin2API v%s\n", gateway.Version)
	fmt.Printf("Data Dir:     %s\n", st.DataDir())
	fmt.Printf("Listen:       %s:%d\n", cfg.Host, cfg.Port)
	fmt.Printf("Prefix-Cache: %v\n", cfg.PrefixCacheEnabled)
	fmt.Printf("Accounts:     %d\n", len(accs))
	for _, a := range accs {
		fmt.Printf("  - %s (%s) tier=%s enabled=%v\n", a.Email, a.ID, a.Subscription.Tier, a.Enabled)
	}
	fmt.Printf("API Keys:     %d\n", len(keys))
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	hostFlag := fs.String("host", "", "Bind host")
	portFlag := fs.Int("port", 0, "Bind port")
	dataDirFlag := fs.String("data-dir", envStr("ROBIN_DATA_DIR", "./data"), "State directory")
	proxyFlag := fs.String("proxy", "", "Outbound proxy URL")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	st, err := store.Open(*dataDirFlag, os.Getenv("ROBIN_ADMIN_PASSWORD"))
	if err != nil {
		return err
	}

	before := st.Settings()
	desired := before
	if h := strings.TrimSpace(*hostFlag); h != "" {
		desired.Host = h
	} else if eh := strings.TrimSpace(os.Getenv("ROBIN_HOST")); eh != "" {
		desired.Host = eh
	}
	if *portFlag > 0 {
		desired.Port = *portFlag
	} else if ep := strings.TrimSpace(os.Getenv("ROBIN_PORT")); ep != "" {
		if p, err := strconv.Atoi(ep); err == nil && p >= 1 && p <= 65535 {
			desired.Port = p
		}
	}
	if p := strings.TrimSpace(*proxyFlag); p != "" {
		desired.OutboundProxy = p
	} else if ep := strings.TrimSpace(os.Getenv("ROBIN_PROXY")); ep != "" {
		desired.OutboundProxy = ep
	}
	if v := strings.TrimSpace(os.Getenv("ROBIN_PREFIX_CACHE")); v == "1" || strings.EqualFold(v, "true") {
		desired.PrefixCacheEnabled = true
	} else if v == "0" || strings.EqualFold(v, "false") {
		desired.PrefixCacheEnabled = false
	}
	if v := strings.TrimSpace(os.Getenv("ROBIN_QUEUE_WAIT_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			desired.QueueWaitMs = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("ROBIN_QUEUE_MAX_PENDING")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			desired.QueueMaxPending = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("ROBIN_POST_TEXT_IDLE_GRACE_MS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			desired.PostTextIdleGraceMs = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("ROBIN_DOWNGRADE_BACKOFF_RETRIES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			desired.DowngradeBackoffRetries = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("ROBIN_NATIVE_YOUTUBE")); v == "1" || strings.EqualFold(v, "true") {
		desired.NativeYoutubeEnabled = true
	}
	if v := strings.TrimSpace(os.Getenv("ROBIN_LOG_LEVEL")); v != "" {
		desired.LogLevel = strings.ToLower(v)
	}

	settingsChanged := desired.Host != before.Host ||
		desired.Port != before.Port ||
		desired.OutboundProxy != before.OutboundProxy ||
		desired.PrefixCacheEnabled != before.PrefixCacheEnabled ||
		desired.QueueWaitMs != before.QueueWaitMs ||
		desired.QueueMaxPending != before.QueueMaxPending ||
		desired.PostTextIdleGraceMs != before.PostTextIdleGraceMs ||
		desired.DowngradeBackoffRetries != before.DowngradeBackoffRetries ||
		desired.NativeYoutubeEnabled != before.NativeYoutubeEnabled ||
		desired.LogLevel != before.LogLevel

	cfg := before
	if settingsChanged {
		cfg, err = st.UpdateSettings(func(s *store.Settings) error {
			s.Host = desired.Host
			s.Port = desired.Port
			s.OutboundProxy = desired.OutboundProxy
			s.PrefixCacheEnabled = desired.PrefixCacheEnabled
			s.QueueWaitMs = desired.QueueWaitMs
			s.QueueMaxPending = desired.QueueMaxPending
			s.PostTextIdleGraceMs = desired.PostTextIdleGraceMs
			s.DowngradeBackoffRetries = desired.DowngradeBackoffRetries
			s.NativeYoutubeEnabled = desired.NativeYoutubeEnabled
			s.LogLevel = desired.LogLevel
			return nil
		})
		if err != nil {
			return err
		}
	}

	logger := logging.New(cfg.LogLevel, 600)
	dialer := proxy.NewDialer(cfg.OutboundProxy)
	eng := engine.New(st, dialer)
	srv := gateway.NewServerWithLogger(eng, logger)

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	allAccs := st.ListAccounts()
	readyAccs := 0
	for _, a := range allAccs {
		if a.Enabled {
			readyAccs++
		}
	}

	banner.Print(os.Stdout, banner.Info{
		ListenAddr:         addr,
		Host:               cfg.Host,
		Port:               strconv.Itoa(cfg.Port),
		ReadyAccounts:      readyAccs,
		TotalAccounts:      len(allAccs),
		PrefixCacheEnabled: cfg.PrefixCacheEnabled,
		Version:            gateway.Version,
	})

	logger.Info("Startup", "版本: v%s | 数据目录: %s | 日志级别: %s", gateway.Version, st.DataDir(), cfg.LogLevel)
	logger.Info("Startup", "账号池已加载 %d 个账号（当前启用 %d 个）", len(allAccs), readyAccs)
	if cfg.OutboundProxy != "" {
		logger.Info("Startup", "已配置全局出站代理: %s", cfg.OutboundProxy)
	}
	if st.NeedsSetup() {
		logger.Warn("Startup", "首次启动：请打开浏览器访问 http://%s/ 直接设置初始管理员密码", addr)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	if srv.Updater != nil {
		srv.Updater.StartBackgroundCheck(bgCtx, 3*time.Second)
	}
	if eng.Catalog != nil {
		eng.Catalog.StartBackgroundSync(bgCtx, 4*time.Second)
	}
	srv.StartUpgradeReprobeIfNeeded(bgCtx)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("Startup", "HTTP 服务异常退出: %v", err)
			return err
		}
	case sig := <-sigCh:
		logger.Info("Startup", "收到退出信号 (%v)，正在优雅关闭服务与出站连接...", sig)
		bgCancel()
		srv.CloseFlows()
		eng.Shutdown()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		logger.Info("Startup", "服务已安全停止")
	}
	return nil
}

func envStr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

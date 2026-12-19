package main

import (
	"binance-proxy/internal/handler"
	"binance-proxy/internal/logcache"
	"binance-proxy/internal/service"
	"context"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	_ "net/http/pprof"

	"github.com/jessevdk/go-flags"
	log "github.com/sirupsen/logrus"
)

const (
	proxyReadTimeout       = 30 * time.Second
	proxyReadHeaderTimeout = 10 * time.Second
	proxyWriteTimeout      = 75 * time.Second
	proxyIdleTimeout       = 120 * time.Second
	proxyShutdownTimeout   = 5 * time.Second
	maxTCPPort             = 65535
)

var errRestart = errors.New("restart requested")

type proxyListener struct {
	server   *http.Server
	listener net.Listener
}

func runProxies(ctx context.Context, cfg Config, restart *handler.Restart) error {
	// Keep the market services alive until in-flight HTTP requests have drained.
	workers, stopWorkers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWorkers()

	var proxies []proxyListener
	for _, market := range []struct {
		class    service.Class
		port     int
		disabled bool
	}{
		{service.SPOT, cfg.SpotAddress, cfg.DisableSpot},
		{service.FUTURES, cfg.FuturesAddress, cfg.DisableFutures},
	} {
		if market.disabled {
			continue
		}
		addr := proxyAddress(market.port)
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("%s listener: %w", market.class, err)
		}
		defer listener.Close() // Also clean up on failure to bind the next market.
		mux := http.NewServeMux()
		mux.HandleFunc("/", handler.NewHandler(workers, market.class, !cfg.DisableFakeKline, cfg.AlwaysShowForwards, restart))
		proxies = append(proxies, proxyListener{newProxyServer(addr, mux, os.Stderr), listener})
		log.Infof("%s websocket proxy listening on %s.", market.class, listener.Addr())
	}
	return serveProxies(ctx, restart.Requested(), proxies)
}

func serveProxies(ctx context.Context, restart <-chan struct{}, proxies []proxyListener) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var wg sync.WaitGroup
	for _, proxy := range proxies {
		wg.Go(func() {
			if err := proxy.server.Serve(proxy.listener); !errors.Is(err, http.ErrServerClosed) {
				stop(err)
			}
		})
	}

	select {
	case <-restart:
		stop(errRestart)
	case <-ctx.Done():
	}

	log.Info("Draining proxy listeners.")
	drain, cancel := context.WithTimeout(context.Background(), proxyShutdownTimeout)
	defer cancel()
	errs := make([]error, len(proxies))
	for i, proxy := range proxies {
		wg.Go(func() {
			if err := proxy.server.Shutdown(drain); err != nil {
				errs[i] = fmt.Errorf("shutdown %s: %w", proxy.server.Addr, err)
				_ = proxy.server.Close()
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}

func proxyAddress(port int) string {
	return fmt.Sprintf(":%d", port)
}

func newProxyServer(address string, handler http.Handler, errorWriter io.Writer) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadTimeout:       proxyReadTimeout,
		ReadHeaderTimeout: proxyReadHeaderTimeout,
		WriteTimeout:      proxyWriteTimeout,
		IdleTimeout:       proxyIdleTimeout,
		ErrorLog: stdlog.New(
			logcache.NewSuppressingWriter(errorWriter),
			"", stdlog.LstdFlags,
		),
	}
}

func handleSignal(cancel context.CancelFunc) {
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer signal.Stop(signalChan)

	waitForShutdownSignal(signalChan, cancel)
}

func waitForShutdownSignal(signalChan <-chan os.Signal, cancel context.CancelFunc) {
	for sig := range signalChan {
		if isShutdownSignal(sig) {
			if cancel != nil {
				cancel()
			}
			return
		}
	}
}

func isShutdownSignal(sig os.Signal) bool {
	switch sig {
	case syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT:
		return true
	default:
		return false
	}
}

type Config struct {
	Verbose            []bool `short:"v" long:"verbose" env:"BPX_VERBOSE" description:"Verbose output (increase with -vv)"`
	SpotAddress        int    `short:"p" long:"port-spot" env:"BPX_PORT_SPOT" description:"Port to which to bind for SPOT markets" default:"8090"`
	FuturesAddress     int    `short:"t" long:"port-futures" env:"BPX_PORT_FUTURES" description:"Port to which to bind for FUTURES markets" default:"8091"`
	DisableFakeKline   bool   `short:"c" long:"disable-fake-candles" env:"BPX_DISABLE_FAKE_CANDLES" description:"Disable generation of fake candles (ohlcv) when sockets have not delivered data yet"`
	DisableSpot        bool   `short:"s" long:"disable-spot" env:"BPX_DISABLE_SPOT" description:"Disable proxying spot markets"`
	DisableFutures     bool   `short:"f" long:"disable-futures" env:"BPX_DISABLE_FUTURES" description:"Disable proxying futures markets"`
	AlwaysShowForwards bool   `short:"a" long:"always-show-forwards" env:"BPX_ALWAYS_SHOW_FORWARDS" description:"Always show requests forwarded via REST even if verbose is disabled"`
}

var (
	config    Config
	parser           = flags.NewParser(&config, flags.Default)
	Version   string = "1.0.7"
	Buildtime string = "2026-12-19"
)

func main() {
	log.SetFormatter(&log.TextFormatter{
		DisableColors: true,
		FullTimestamp: true,
	})

	installLogcacheHooks()

	log.Infof("Binance proxy version %s, build time %s", Version, Buildtime)

	if _, err := parser.Parse(); err != nil {
		if isHelpError(err) {
			os.Exit(0)
		}
		log.Fatal(err)
	}

	configureLogging(config.Verbose)

	if log.GetLevel() > log.InfoLevel {
		log.Infof("Set level to %s", log.GetLevel())
	}

	if err := validateConfig(config); err != nil {
		log.Fatal(err)
	}

	if !config.DisableFakeKline {
		log.Infof("Fake candles are enabled for faster processing, the feature can be disabled with --disable-fake-candles or -c")
	}

	if config.AlwaysShowForwards {
		log.Infof("Always show forwards is enabled, all API requests, that can't be served from websockets cached will be logged.")
	}

	ctx, cancel := context.WithCancel(context.Background())
	go handleSignal(cancel)
	restart := handler.NewRestart(os.Getenv("BPX_RESTART_TOKEN"))
	err := runProxies(ctx, config, restart)
	if errors.Is(err, errRestart) {
		log.Info("Restart requested. Exiting for the process supervisor.")
		os.Exit(1)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func installLogcacheHooks() {
	// Route logcache output through logrus for consistent formatting/levels.
	logcache.SetLoggerHook(func(level, msg string) {
		switch level {
		case "warn":
			log.Warn(msg)
		case "error":
			log.Error(msg)
		case "info":
			log.Info(msg)
		default:
			log.Print(msg)
		}
	})
	logcache.SetWriterHook(func(msg string) {
		log.Warnf("http: %s", trimTrailingNewline(msg))
	})
}

func trimTrailingNewline(msg string) string {
	if len(msg) > 0 && msg[len(msg)-1] == '\n' {
		return msg[:len(msg)-1]
	}
	return msg
}

func isHelpError(err error) bool {
	var flagsErr *flags.Error
	return errors.As(err, &flagsErr) && flagsErr.Type == flags.ErrHelp
}

func configureLogging(verbose []bool) {
	log.SetLevel(logLevelForVerbosity(verbose))
}

func logLevelForVerbosity(verbose []bool) log.Level {
	switch {
	case len(verbose) >= 2:
		return log.TraceLevel
	case len(verbose) == 1:
		return log.DebugLevel
	default:
		return log.InfoLevel
	}
}

func validateConfig(cfg Config) error {
	if cfg.DisableSpot && cfg.DisableFutures {
		return errors.New("can't start if both SPOT and FUTURES are disabled")
	}
	if !cfg.DisableSpot && !validTCPPort(cfg.SpotAddress) {
		return fmt.Errorf("invalid SPOT port %d", cfg.SpotAddress)
	}
	if !cfg.DisableFutures && !validTCPPort(cfg.FuturesAddress) {
		return fmt.Errorf("invalid FUTURES port %d", cfg.FuturesAddress)
	}
	if !cfg.DisableSpot && !cfg.DisableFutures && cfg.SpotAddress == cfg.FuturesAddress {
		return fmt.Errorf("SPOT and FUTURES ports must be different: %d", cfg.SpotAddress)
	}

	return nil
}

func validTCPPort(port int) bool {
	return port > 0 && port <= maxTCPPort
}

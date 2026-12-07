// Package main implements the chess server application with RESTful API,
// user authentication, and optional web UI serving capabilities.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	netmail "net/mail"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lixenwraith/chess/cmd/chess-server/cli"
	"github.com/lixenwraith/chess/internal/server/http"
	"github.com/lixenwraith/chess/internal/server/metrics"
	"github.com/lixenwraith/chess/internal/server/processor"
	"github.com/lixenwraith/chess/internal/server/service"
	"github.com/lixenwraith/chess/internal/server/storage"
	"github.com/lixenwraith/chess/internal/server/webserver"

	"github.com/gofiber/fiber/v3"
	fiberlog "github.com/gofiber/fiber/v3/log"
	"github.com/lixenwraith/log"
	"github.com/lixenwraith/log/compat"
	"github.com/lixenwraith/mail"
)

const (
	gracefulShutdownTimeout = time.Second * 5
)

// version is set at link time (make: -X main.version=...); /health reports it
// so a deployment can be checked against the build it should be running.
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "db" {
		if err := cli.Run(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "CLI error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	var (
		apiHost     = flag.String("api-host", "localhost", "API server host")
		apiPort     = flag.Int("api-port", 8080, "API server port")
		dev         = flag.Bool("dev", false, "Development mode (relaxed rate limits)")
		dsn         = flag.String("dsn", "", "PostgreSQL connection string (default $CHESS_DSN; persistence is disabled if empty)")
		pidPath     = flag.String("pid", "", "Optional path to write PID file")
		pidLock     = flag.Bool("pid-lock", false, "Lock PID file to allow only one instance (requires -pid)")
		logLevel    = flag.String("log-level", "info", "Log level: debug, info, warn, or error")
		logHTTP     = flag.Bool("log-http", true, "Log HTTP requests")
		proxies     = flag.String("trusted-proxies", "", "Comma-separated reverse-proxy IPs/CIDRs whose -proxy-header is trusted for client IPs")
		proxyHeader = flag.String("proxy-header", "X-Real-IP", "Header carrying the client IP from a trusted proxy")
		finishedTTL = flag.Duration("finished-game-ttl", service.FinishedGameTTL, "How long completed games remain in memory (0 disables eviction)")
		anonTTL     = flag.Duration("anonymous-game-ttl", service.AnonymousGameTTL, "How long games without a registered player survive after their last activity, in memory and in the database (0 keeps them)")
		idleTTL     = flag.Duration("idle-game-ttl", service.IdleGameTTL, "How long an unfinished game with a registered player stays in memory after its last activity; it stays stored (0 keeps it)")
		maxUsers    = flag.Int("max-users", service.DefaultMaxUsers, "Accounts at which public registration closes (0 = no limit; CLI-created accounts are not limited)")
		jwtFile     = flag.String("jwt-secret-file", "", "File holding a stable JWT signing key, mode 0600, at least 32 bytes (default $CHESS_JWT_SECRET_FILE)")
		dbCleanup   = flag.String("db-cleanup", "off", "Hourly integrity sweep of stored games and accounts: off, report (log only), or delete")
		metricsTick = flag.Duration("metrics-interval", time.Minute, "How often the server's measures are logged as one \"metrics\" line (0 disables)")

		// Password recovery by email: a transport (SMTP relay, or a directory
		// of .eml files for development) and the web client's address, which
		// the emailed link opens. Without a transport, recovery is off. The
		// address's host also names this server in exported PGN (Site).
		smtpHost     = flag.String("smtp-host", "", "SMTP relay for password-reset email (recovery is off when empty)")
		smtpPort     = flag.Int("smtp-port", 25, "SMTP relay port")
		smtpUser     = flag.String("smtp-user", "", "SMTP user name (optional; the password comes from -smtp-password-file)")
		smtpPassFile = flag.String("smtp-password-file", "", "File holding the SMTP password, mode 0600")
		mailFrom     = flag.String("mail-from", "", "Sender address of server email, e.g. \"Chess <chess@example.com>\"")
		mailDir      = flag.String("mail-dir", "", "Write email to .eml files in this directory instead of sending (development)")
		publicURL    = flag.String("public-url", "", "Web client address: emailed links open it, and its host is the Site of exported games, e.g. https://example.com/chess/web-client/")

		serve     = flag.Bool("serve", false, "Enable web UI server")
		webHost   = flag.String("web-host", "localhost", "Web UI server host")
		webPort   = flag.Int("web-port", 9090, "Web UI server port")
		webAPIURL = flag.String("web-api-url", "", "Browser-visible API base URL (defaults to the API listen address)")
	)
	flag.Parse()
	// Environment fallbacks are applied after parsing so -h never prints a
	// DSN, which may contain a password.
	if *dsn == "" {
		*dsn = os.Getenv("CHESS_DSN")
	}
	if *jwtFile == "" {
		*jwtFile = os.Getenv("CHESS_JWT_SECRET_FILE")
	}

	// One logger writes the server's slog records, Fiber's messages and the
	// request lines to stderr.
	logger, err := log.NewBuilder().Format("txt").TimestampUTC(true).LevelString(*logLevel).Build()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Invalid -log-level:", err)
		os.Exit(1)
	}
	if err := logger.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "Failed to start the logger:", err)
		os.Exit(1)
	}
	defer logger.Shutdown(gracefulShutdownTimeout)
	slog.SetDefault(slog.New(compat.NewSlogHandler(logger)))
	fiberLog := compat.NewFiberAdapter(logger)
	fiberlog.SetLogger(compat.FiberLogger[fiberlog.Level, any, fiberlog.CommonLogger]{FiberAdapter: fiberLog})
	var requestLog io.Writer
	if *logHTTP {
		requestLog = fiberLog
	}

	trustedProxies, err := parseTrustedProxies(*proxies)
	if err != nil {
		fatal(logger, "invalid -trusted-proxies", "error", err)
	}

	if *pidLock && *pidPath == "" {
		fatal(logger, "-pid-lock requires -pid")
	}

	if *pidPath != "" {
		cleanup, err := managePIDFile(*pidPath, *pidLock)
		if err != nil {
			fatal(logger, "failed to manage PID file", "error", err)
		}
		defer cleanup()
		slog.Info("PID file created", "path", *pidPath, "lock", *pidLock)
	}

	// The DSN is never logged: it may carry a password when peer or .pgpass
	// authentication is not used.
	var store *storage.Store
	if *dsn != "" {
		slog.Info("initializing PostgreSQL storage")
		var err error
		store, err = storage.NewStore(*dsn)
		if err != nil {
			fatal(logger, "failed to initialize storage", "error", err)
		}
		if err := store.InitDB(); err != nil {
			fatal(logger, "failed to initialize schema", "error", err)
		}
	} else {
		slog.Info("persistent storage disabled (use -dsn or CHESS_DSN to enable)")
	}

	// JWT signing key: a key file keeps sessions valid across restarts; without
	// one, dev mode uses a fixed key and production generates a per-process key.
	var jwtSecret []byte
	switch {
	case *jwtFile != "":
		var err error
		if jwtSecret, err = loadJWTSecret(*jwtFile); err != nil {
			fatal(logger, "failed to load JWT secret", "error", err)
		}
		slog.Info("JWT secret loaded from file (sessions survive restarts)")
	case *dev:
		jwtSecret = []byte("dev-secret-minimum-32-characters-long")
		slog.Info("using fixed JWT secret (dev mode)")
	default:
		jwtSecret = make([]byte, 32)
		rand.Read(jwtSecret)
		slog.Info("JWT secret generated (sessions valid until restart; use -jwt-secret-file to persist)")
	}

	svc, err := service.New(store, jwtSecret)
	clear(jwtSecret) // the JWT manager keeps its own copy
	if err != nil {
		fatal(logger, "failed to initialize service", "error", err)
	}
	svc.SetFinishedGameTTL(*finishedTTL)
	svc.SetAnonymousGameTTL(*anonTTL)
	svc.SetIdleGameTTL(*idleTTL)
	svc.SetMaxUsers(*maxUsers)
	integrity, err := service.ParseIntegrityMode(*dbCleanup)
	if err != nil {
		fatal(logger, "invalid -db-cleanup", "error", err)
	}
	if integrity != service.IntegrityOff && store == nil {
		fatal(logger, "-db-cleanup requires a database (-dsn)", "mode", integrity)
	}
	svc.SetIntegrityMode(integrity)

	if *publicURL != "" {
		u, err := url.Parse(*publicURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			fatal(logger, "invalid -public-url: must be absolute (https://host/chess/web-client/)", "url", *publicURL)
		}
		svc.SetSite(u.Hostname())
	}

	// Password recovery needs mail and the client's public address.
	sender, err := mailSender(*smtpHost, *smtpPort, *smtpUser, *smtpPassFile, *mailDir, *mailFrom)
	switch {
	case err != nil:
		fatal(logger, "invalid mail configuration", "error", err)
	case sender == nil:
		slog.Info("password recovery disabled (no -smtp-host or -mail-dir)")
	case store == nil:
		fatal(logger, "password recovery (-smtp-host or -mail-dir) requires a database (-dsn)")
	case *publicURL == "":
		fatal(logger, "password recovery requires -public-url, the web client address that reset links open")
	default:
		if err := svc.SetMailer(sender, *mailFrom, *publicURL); err != nil {
			fatal(logger, "invalid -public-url", "error", err)
		}
		slog.Info("password recovery enabled", "transport", sender, "from", *mailFrom, "links", *publicURL)
	}

	// The server's lifetime: requests and the cleanup job run within it.
	serverCtx, serverCancel := context.WithCancel(context.Background())
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		svc.RunCleanupJob(serverCtx, service.CleanupJobInterval)
	}()

	proc, err := processor.New(svc)
	if err != nil {
		serverCancel()
		<-cleanupDone
		svc.Shutdown(gracefulShutdownTimeout)
		fatal(logger, "failed to initialize processor", "error", err)
	}

	if *metricsTick > 0 {
		go metrics.Report(serverCtx, *metricsTick, svc.Metrics, proc.Metrics)
	}

	app := http.NewFiberApp(proc, svc, http.Options{
		DevMode:        *dev,
		RequestLog:     requestLog,
		TrustedProxies: trustedProxies,
		ProxyHeader:    *proxyHeader,
		Version:        version,
		Context:        serverCtx,
	})

	apiAddr := fmt.Sprintf("%s:%d", *apiHost, *apiPort)

	go func() {
		base := "http://" + apiAddr
		slog.Info("API server starting", "version", version, "url", base)
		if *dev {
			slog.Info("rate limit: 20 requests/second per IP (dev mode)")
		} else {
			slog.Info("rate limit: 10 requests/second per IP")
		}
		if len(trustedProxies) > 0 {
			slog.Info("client IP from trusted proxies", "header", *proxyHeader, "proxies", trustedProxies)
		} else {
			slog.Info("client IP: TCP peer (behind a reverse proxy, set -trusted-proxies or all clients share one rate limit)")
		}
		if store != nil {
			slog.Info("storage enabled (PostgreSQL)")
		} else {
			slog.Info("storage disabled (auth features unavailable)")
		}
		slog.Info("API endpoints", "games", base+"/api/games", "auth", base+"/api/auth/[register|login|me]", "health", base+"/health")

		if err := app.Listen(apiAddr, fiber.ListenConfig{DisableStartupMessage: true}); err != nil {
			slog.Error("API server listen failed", "error", err)
		}
	}()

	if *serve {
		webAddr := fmt.Sprintf("%s:%d", *webHost, *webPort)
		apiURL := fmt.Sprintf("http://%s", apiAddr)
		if *webAPIURL != "" {
			apiURL = *webAPIURL
		}

		go func() {
			slog.Info("web UI server starting", "url", "http://"+webAddr, "api", apiURL)
			if err := webserver.Start(*webHost, *webPort, apiURL, requestLog); err != nil {
				slog.Error("web UI server failed", "error", err)
			}
		}()
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit

	slog.Info("shutting down servers")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), gracefulShutdownTimeout)
	defer shutdownCancel()

	// Long-polls hold no state: end them first, so the drain waits only for
	// requests doing work. Cancelling the server context then stops what
	// outlived the drain, and the cleanup job, before storage closes.
	if err = svc.EndWaits(gracefulShutdownTimeout); err != nil {
		slog.Error("long-poll shutdown failed", "error", err)
	}
	if err = app.ShutdownWithContext(shutdownCtx); err != nil {
		slog.Error("server forced to shut down", "error", err)
	}
	serverCancel()
	<-cleanupDone

	// Close processor before the service so engine callbacks have settled.
	if err = proc.Close(); err != nil {
		slog.Error("processor close failed", "error", err)
	}

	if err = svc.Shutdown(gracefulShutdownTimeout); err != nil {
		slog.Error("service shutdown failed", "error", err)
	}

	slog.Info("servers exited")
}

// fatal logs msg and exits once the logger has written it, which it does from
// its own goroutine; like log.Fatal, it skips deferred calls.
func fatal(logger *log.Logger, msg string, args ...any) {
	slog.Error(msg, args...)
	_ = logger.Shutdown(gracefulShutdownTimeout)
	os.Exit(1)
}

// mailSender is the transport the mail flags name: an SMTP relay, a directory
// of .eml files for development, or nil when neither is given. The relay gets
// one attempt on one connection a message, with STARTTLS when it offers it.
func mailSender(host string, port int, user, passwordFile, dir, from string) (mail.Sender, error) {
	switch {
	case host != "" && dir != "":
		return nil, errors.New("-smtp-host and -mail-dir are exclusive")
	case host == "" && dir == "":
		return nil, nil
	case from == "":
		return nil, errors.New("-mail-from is required with a mail transport")
	case (user == "") != (passwordFile == ""):
		return nil, errors.New("-smtp-user and -smtp-password-file go together")
	}
	if _, err := netmail.ParseAddress(from); err != nil {
		return nil, fmt.Errorf("-mail-from %q: %w", from, err)
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("-mail-dir: %w", err)
		}
		return mail.Dir{Path: dir}, nil
	}
	config := mail.Config{
		Host: host, Port: port, Username: user,
		TLS: mail.OpportunisticTLS, MaxRetries: -1, ConnMaxIdleTime: -1,
	}
	if passwordFile != "" {
		secret, err := loadSecret("SMTP password", passwordFile, 1)
		if err != nil {
			return nil, err
		}
		config.Password = string(secret)
	}
	return mail.NewClient(config)
}

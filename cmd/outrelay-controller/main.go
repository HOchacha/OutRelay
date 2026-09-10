// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 BoanLab @ Dankook University

// outrelay-controller is the control-plane process. A single gRPC
// server hosts three services backed by one SQLite database:
//
//   - Registry: service registration, resolve, change-watch, relay
//     self-register.
//   - Policy:   add/remove/list rules plus a snapshot+live Watch stream
//     relays subscribe to.
//   - Audit:    record stream-open decisions and serve history queries.
//
// The PKI primitives in pkg/pki (CA, enrollment-token issuer) are
// linked in but not yet exposed over gRPC. For now, agents bootstrap
// from a token/cert pair provisioned on disk.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	pb "github.com/boanlab/OutRelay/lib/control/v1"
	"github.com/boanlab/OutRelay/lib/observe"
	"github.com/boanlab/OutRelay/pkg/audit"
	"github.com/boanlab/OutRelay/pkg/policy"
	"github.com/boanlab/OutRelay/pkg/registry"
	"github.com/boanlab/OutRelay/pkg/registry/store"
)

// Version is stamped at link time via -ldflags '-X main.Version=...'.
var Version = "dev"

func main() {
	var (
		listen      = flag.String("listen", "127.0.0.1:7444", "gRPC listen address")
		dsn         = flag.String("db", "outrelay-controller.db", "SQLite DSN (use ':memory:' for tests)")
		debugListen = flag.String("debug-listen", "127.0.0.1:9101", "localhost-only debug HTTP (/debug/metrics, /debug/pprof). Empty disables.")
		logFormat   = flag.String("log-format", "text", "log format: text or json")
		logLevel    = flag.String("log-level", "info", "log level: debug, info, warn, error")
		showVersion = flag.Bool("version", false, "print version and exit")
		stopTimeout = flag.Duration("stop-timeout", 5*time.Second, "max wait for in-flight RPCs on SIGTERM before forcing the gRPC server closed")
		// mTLS for the gRPC listener. All three flags must be set
		// together to enable TLS; if any is empty the server falls
		// back to insecure plaintext (current default — preserves
		// the in-process test harness path).
		certPath = flag.String("cert", "", "PEM-encoded server cert. Set with -key and -ca to enable mTLS.")
		keyPath  = flag.String("key", "", "PEM-encoded server key.")
		caPath   = flag.String("ca", "", "PEM-encoded client CA bundle. Relays must present a cert signed by it.")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(Version)
		return
	}

	logger := newLogger(*logFormat, *logLevel)

	ctx, cancel := signalContext()
	defer cancel()

	st, err := store.Open(ctx, *dsn)
	if err != nil {
		logger.Error("open store", "err", err)
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	obsReg := observe.NewRegistry()
	if *debugListen != "" {
		go func() {
			if err := observe.ServeDebug(ctx, *debugListen, obsReg); err != nil {
				logger.Warn("debug http", "err", err)
			}
		}()
	}

	srvOpts, err := buildServerOpts(*certPath, *keyPath, *caPath)
	if err != nil {
		logger.Error("controller: load tls", "err", err)
		os.Exit(1)
	}
	if len(srvOpts) > 0 {
		logger.Info("controller: gRPC mTLS enabled",
			"cert", *certPath, "ca", *caPath)
	} else {
		logger.Warn("controller: gRPC TLS disabled — peers connect in plaintext (set -cert/-key/-ca to enable)")
	}
	srv := grpc.NewServer(srvOpts...)
	regSrv := registry.New(st, logger)
	polSrv := policy.New(st, logger)
	pb.RegisterRegistryServer(srv, regSrv)
	pb.RegisterPolicyServer(srv, polSrv)
	pb.RegisterAuditServer(srv, audit.New(st, obsReg, logger))

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		logger.Error("listen", "err", err)
		os.Exit(1)
	}
	logger.Info("controller listening", "addr", ln.Addr(), "db", *dsn, "version", Version)

	go func() {
		<-ctx.Done()
		logger.Info("controller: graceful stop starting")
		// Relays hold their registry/policy Watch streams open for
		// life, and GracefulStop waits for every in-flight RPC — so
		// end the watches first, and cap the wait so a stuck RPC
		// cannot hold the process until systemd SIGKILLs it.
		regSrv.Close()
		polSrv.Close()
		stopped := make(chan struct{})
		go func() { srv.GracefulStop(); close(stopped) }()
		select {
		case <-stopped:
			logger.Info("controller: graceful stop complete")
		case <-time.After(*stopTimeout):
			logger.Warn("controller: graceful stop timed out; forcing", "timeout", *stopTimeout)
			srv.Stop()
		}
	}()
	if err := srv.Serve(ln); err != nil {
		logger.Error("serve", "err", err)
		os.Exit(1)
	}
}

// buildServerOpts returns gRPC server options for mTLS when all three
// PEM paths are set; otherwise it returns nil and the caller falls
// back to plaintext. A partial config (only cert+key, or only ca) is
// an operator error and surfaces as a startup failure rather than
// silently downgrading.
func buildServerOpts(certPath, keyPath, caPath string) ([]grpc.ServerOption, error) {
	anySet := certPath != "" || keyPath != "" || caPath != ""
	allSet := certPath != "" && keyPath != "" && caPath != ""
	if !anySet {
		return nil, nil
	}
	if !allSet {
		return nil, fmt.Errorf("controller: -cert/-key/-ca must all be set or all be empty")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("controller: load cert/key: %w", err)
	}
	// #nosec G304 -- caPath is an operator-supplied CLI flag and is trusted input.
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("controller: read ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("controller: ca bundle %q contained no PEM cert", caPath)
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
	}
	return []grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsConf))}, nil
}

func newLogger(format, level string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: parseLogLevel(level)}
	var h slog.Handler
	if format == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	return slog.New(h)
}

func parseLogLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	sigC := make(chan os.Signal, 1)
	signal.Notify(sigC, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigC
		cancel()
	}()
	return ctx, cancel
}

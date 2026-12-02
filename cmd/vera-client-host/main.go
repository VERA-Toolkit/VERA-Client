// SPDX-License-Identifier: Apache-2.0

// Command vera-client-host runs the development-only local Client host: one
// page and a same-origin JSON API on loopback.
//
// It is not a production entry point. It binds only to 127.0.0.1, has no
// authentication, authorization lifecycle or transport security, and starts
// only with an explicit --agent URL. The actual listen address fixes the
// accepted Host and Origin and is printed at startup. It opens the local client
// store before serving and does not migrate, scan or repair it.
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
	"syscall"
	"time"

	client "github.com/VERA-Toolkit/VERA-Client"
	"github.com/VERA-Toolkit/VERA-Client/internal/hostapi"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("vera-client-host", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	listen := fs.String("listen", "127.0.0.1:8787", "loopback listen address, 127.0.0.1 only (port 0 picks a free port)")
	agent := fs.String("agent", "", "Agent development host base URL, for example http://127.0.0.1:51760")
	dir := fs.String("dir", "", "client store directory (default %LOCALAPPDATA%\\VERA\\client)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *agent == "" {
		fmt.Fprintln(os.Stderr, "refusing to start: --agent is required")
		fmt.Fprintln(os.Stderr, "this host is local-development, loopback-only and same-origin-checked")
		return 2
	}
	if err := validateLoopbackAddr(*listen); err != nil {
		fmt.Fprintf(os.Stderr, "invalid listen address: %v\n", err)
		return 2
	}

	store, info, err := client.Open(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open client store: %v\n", err)
		return 1
	}
	defer func() { _ = store.Close() }()
	if info.RecoveredUnclean {
		log.Printf("previous client session was not closed cleanly; existing data was left intact")
	}
	storeDir := *dir
	if storeDir == "" {
		storeDir = client.DefaultDir()
	}

	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		return 1
	}
	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		_ = listener.Close()
		fmt.Fprintf(os.Stderr, "refusing non-loopback listener %q\n", listener.Addr())
		return 1
	}

	handler, err := hostapi.NewHandler(hostapi.Config{
		AgentBaseURL: *agent,
		Store:        store,
		ListenAddr:   listener.Addr().String(),
	})
	if err != nil {
		_ = listener.Close()
		fmt.Fprintf(os.Stderr, "build local host: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("!!! LOCAL DEVELOPMENT ONLY: loopback-only, same-origin-checked, agent-instance-pinned, no user auth/TLS !!!")
	log.Printf("agent=%s store=%s", *agent, storeDir)
	log.Printf("listening on http://%s (same-origin page at http://%s/)", listener.Addr(), listener.Addr())

	if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	return 0
}

// validateLoopbackAddr accepts only an explicit 127.0.0.1 host and a valid
// port. An empty or wildcard host is not loopback.
func validateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	if host != "127.0.0.1" {
		return fmt.Errorf("listen address must be 127.0.0.1, got %q", host)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 0 || n > 65535 {
		return fmt.Errorf("invalid listen port %q", port)
	}
	return nil
}

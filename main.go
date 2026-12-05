// PocketForge — a phone-first, self-hosted GitHub clone for Termux.
// Author: Vaibhav — https://github.com/thisisforlearn
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"pocketforge/internal/store"
	"pocketforge/internal/web"
)

const version = "0.1.0"

func envDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func main() {
	addr := flag.String("addr", envDefault("POCKETFORGE_ADDR", ":8080"), "listen address")
	dataDir := flag.String("data", envDefault("POCKETFORGE_DATA_DIR", "data"), "data directory (keep in Termux home, never /sdcard)")
	flag.Parse()

	// Soft memory limit: keeps Go GC aggressive so Android's LMK doesn't kill us.
	// Honour GOMEMLIMIT if the launcher/run-script set it; else 200MiB (Realme 6 has 8GiB,
	// but a single binary should stay lean; tunable via env).
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(200 << 20)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}
	_ = runtime.GOOS

	reposDir := filepath.Join(*dataDir, "repos")
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		log.Fatalf("create repos dir: %v", err)
	}
	if strings.Contains(filepath.ToSlash(*dataDir), "/sdcard") || strings.Contains(filepath.ToSlash(*dataDir), "/storage/emulated") {
		log.Printf("WARNING: data dir looks like shared storage (/sdcard) — 10x slower and loses exec perms. Move to Termux home (~).")
	}

	st, err := store.Open(filepath.Join(*dataDir, "pocketforge.db"))
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.DB.Close()

	srv, err := web.New(web.Config{
		SiteName:       envDefault("POCKETFORGE_SITE_NAME", "PocketForge"),
		DataDir:        *dataDir,
		ReposDir:       reposDir,
		Version:        version,
		MaxPushBytes:   int64(parseMB(envDefault("POCKETFORGE_MAX_PUSH_MB", "1024"))) << 20,
		PushChunkBytes: int64(90) << 20,
		PartBytes:      int64(40) << 20,
	}, st)
	if err != nil {
		log.Fatalf("web: %v", err)
	}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		log.Printf("shutdown signal received, draining (25s)…")
		shCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shCtx)
	}()

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen %s: %v", *addr, err)
	}
	fmt.Printf("PocketForge v%s — author Vaibhav (https://github.com/thisisforlearn)\n", version)
	printLANHints(ln.Addr().String())
	log.Printf("listening on %s  data=%s", ln.Addr().String(), *dataDir)
	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
	log.Printf("stopped cleanly")
}

func parseMB(s string) int {
	var n int
	fmt.Sscanf(s, "%d", &n)
	if n <= 0 {
		return 1024
	}
	if n > 2048 {
		log.Printf("WARNING: POCKETFORGE_MAX_PUSH_MB=%d clamped to 2048 (phone flash protection)", n)
		return 2048
	}
	return n
}

func printLANHints(addr string) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		// addr like ":8080" splits fine; bare "8080" does not.
		host, port = "", addr
	}
	if port == "" {
		port = "8080"
	}
	// Only print LAN URLs when bound to a wildcard address; a loopback bind
	// would make them unreachable lies.
	if host != "" && host != "0.0.0.0" && host != "::" {
		fmt.Printf("  open: http://%s:%s (bind address)\n", host, port)
		return
	}
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil && ip.To4() != nil {
				fmt.Printf("  open: http://%s:%s\n", ip.String(), port)
			}
		}
	}
}

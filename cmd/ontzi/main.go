// Command ontzi leases disposable Kata microVM build containers to agents.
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
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	nr "github.com/carlos-sarmiento/nebartva/go/nebartvaresource"

	"github.com/carlos-sarmiento/ontzi/internal/auth"
	"github.com/carlos-sarmiento/ontzi/internal/config"
	"github.com/carlos-sarmiento/ontzi/internal/keys"
	"github.com/carlos-sarmiento/ontzi/internal/lifecycle"
	"github.com/carlos-sarmiento/ontzi/internal/mcpapi"
	"github.com/carlos-sarmiento/ontzi/internal/runtime"
	"github.com/carlos-sarmiento/ontzi/internal/sshproxy"
	"github.com/carlos-sarmiento/ontzi/internal/store"
	"github.com/carlos-sarmiento/ontzi/internal/telemetry"
)

// version is set at build time (-ldflags "-X main.version=vYYYY.MM.DD").
var version = "dev"

// logAlerts logs an operator alert and counts it (ontzi.alerts by title);
// Grafana alerts on the counter. ontzi sends nothing anywhere else.
type logAlerts struct {
	log *slog.Logger
	tel *telemetry.Telemetry
}

func (a logAlerts) Alert(ctx context.Context, title, msg string) {
	a.log.Warn("alert", "title", title, "msg", msg)
	a.tel.Alert(ctx, title)
}

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "status" || os.Args[1] == "events") {
		if err := operatorCommand(context.Background(), os.Args[1], os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "ontzi:", err)
			os.Exit(1)
		}
		return
	}
	configPath := flag.String("config", "", "path of the configuration file")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*configPath, log); err != nil {
		log.Error("ontzi stopped", "err", err)
		os.Exit(1)
	}
}

func run(configPath string, log *slog.Logger) error {
	if configPath == "" {
		return errors.New("-config is required")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	paths := runtime.DefaultHostPaths
	if err := runtime.EnableMemoryController(paths.Cgroup); err != nil {
		return fmt.Errorf("cgroup %s: %w", paths.Cgroup, err)
	}
	rt, err := runtime.NewHost(ctx, runtime.HostConfig{
		ContainerdSocket: cfg.ContainerdSocket, KataConfig: cfg.KataConfig, GuestImage: cfg.GuestImage,
		CNIConfDir: cfg.CNIConfDir, CNIBinDir: cfg.CNIBinDir, Paths: paths,
	})
	if err != nil {
		return err
	}
	defer rt.Close()
	if err := rt.PullImage(ctx); err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state", "ontzi.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	hostName, _ := os.Hostname()
	tel, err := telemetry.New(ctx, cfg.OTLP.BaseURL, version, hostName, 30*time.Second, func(ctx context.Context) (telemetry.Snapshot, error) {
		sum, err := st.Summarize(ctx, cfg.Limits.VMBaseMiB)
		return telemetry.Snapshot{ByState: sum.ByState, AllocatedMiB: sum.AllocatedMiB, PoolMiB: int64(cfg.Limits.MemoryPoolGiB) * 1024,
			BackupsAvailable: sum.BackupsAvailable, BackupBytes: sum.BackupBytes}, err
	})
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tel.Shutdown(sctx)
	}()
	tel.Seed(ctx, lifecycle.AlertTitles)
	log = slog.New(telemetry.Tee{log.Handler(), tel.Handler})

	m := lifecycle.New(cfg, st, rt, logAlerts{log, tel}, log)
	if err := m.EnsureDirs(); err != nil {
		return err
	}
	m.SetLeftoverDirs(paths.KataVM, paths.KataSandboxes, paths.KataShared, paths.TaskDir)

	hostKey, err := keys.LoadOrCreate(filepath.Join(cfg.DataDir, "state", "ssh_host_ed25519_key"), "ontzi-proxy")
	if err != nil {
		return err
	}
	proxy := sshproxy.New(st, m, hostKey, log)
	m.SetSessionCloser(proxy)

	authorizer := nr.NewAuthorizer(cfg.Nebartva)
	policy, err := auth.ValidationPolicy()
	if err != nil {
		return err
	}
	_, sshPortStr, _ := net.SplitHostPort(cfg.ListenSSH)
	sshPort, _ := strconv.Atoi(sshPortStr)
	api := &mcpapi.Server{M: m, SSHHost: cfg.SSHHost, SSHPort: sshPort, HostKey: hostKey.PublicKey(), PublicURL: cfg.PublicOrigin, Version: version, Log: log, IdentityFrom: auth.From}

	mux := http.NewServeMux()
	mux.Handle("/mcp", nr.Middleware(authorizer, nr.MiddlewareOptions{Resolve: auth.Route, RejectOtherCredentials: true, Render: nr.JSONRPCRenderer})(mcpapi.AcceptStreamable(api.Handler())))
	mux.Handle("/transfers/", nr.Middleware(authorizer, nr.MiddlewareOptions{Resolve: auth.TransferRoute, RejectOtherCredentials: true})(api.TransferHandler()))
	nr.RegisterCallbacks(mux, cfg.Nebartva, policy, auth.RevocationHook(m.RevokeGrant))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := rt.Ping(r.Context()); err != nil {
			http.Error(w, "containerd unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})

	httpSrv := &http.Server{Addr: cfg.ListenMCP, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	sshL, err := net.Listen("tcp", cfg.ListenSSH)
	if err != nil {
		return err
	}
	httpL, err := net.Listen("tcp", cfg.ListenMCP)
	if err != nil {
		sshL.Close()
		return err
	}
	errc := make(chan error, 2)
	go func() { errc <- fmt.Errorf("ssh: %w", proxy.Serve(sshL)) }()
	go func() { errc <- fmt.Errorf("http: %w", httpSrv.Serve(httpL)) }()
	go m.RunReconciler(ctx, cfg.Limits.ReconcileInterval.Duration)
	go func() {
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := rt.PullImage(ctx); err != nil {
					log.Error("guest image pull", "err", err)
				}
			}
		}
	}()
	log.Info("ontzi started", "version", version, "mcp", cfg.ListenMCP, "ssh", cfg.ListenSSH)

	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	sshL.Close()
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpSrv.Shutdown(shut)
	m.Wait()
	return err
}

// PK95 Time is an NTP server for the LAN: chrony in a container, configured through a JSON API
// for PK95 Core (docs/design.md, docs/api.md).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"pk95time/internal/api"
	"pk95time/internal/chrony"
	"pk95time/internal/config"
	"pk95time/internal/demo"
	"pk95time/internal/events"
	"pk95time/internal/monitor"
	"pk95time/internal/netcfg"
	"pk95time/internal/store"
	"pk95time/internal/web"
)

// version is set at build time (-ldflags "-X main.version=1.2.3").
var version = "1.8.0"

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := run(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

// chronyUser returns chronyd's user and a chown function for its directories. Without the
// user (e.g. in tests) chronyd keeps its compiled-in default and nothing is chowned.
func chronyUser() (string, func(string) error) {
	name := os.Getenv("PK95TIME_CHRONY_USER")
	if name == "" {
		name = "_chrony"
	}
	u, err := user.Lookup(name)
	if err != nil {
		slog.Warn("chrony user not found, directories stay as they are", "user", name)
		return "", nil
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return name, func(path string) error { return os.Chown(path, uid, gid) }
}

func run() error {
	env := config.FromEnv()
	start := time.Now()
	if env.Demo {
		// Demo (internal/demo): fresh sample data in a temporary directory, never the data volume.
		dir, err := os.MkdirTemp("", "pk95time-demo-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		env.DataDir, env.RunDir = filepath.Join(dir, "data"), filepath.Join(dir, "run")
		env.UIUser, env.UIPassword, env.UIPasswordHash, env.UIURL = demo.User, demo.Password, "", ""
		slog.Info("demo mode: sample data in a temporary directory, nothing leaves the app", "dir", dir)
	}
	if err := os.MkdirAll(env.DataDir, 0o711); err != nil {
		return err
	}
	// chronyd runs as its own user and must reach data/chrony (drift file, dumps, NTS keys):
	// search permission only, the directory stays unlistable.
	if fi, err := os.Stat(env.DataDir); err == nil && fi.Mode().Perm()&0o001 == 0 {
		if err := os.Chmod(env.DataDir, fi.Mode().Perm()|0o001); err != nil {
			return err
		}
	}
	st, err := store.Open(filepath.Join(env.DataDir, "pk95time.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if env.Demo {
		if err := demo.Seed(st, start); err != nil {
			return err
		}
	}

	token := env.Token
	if env.CoreMode {
		token = env.CoreToken
	}
	switch {
	case len(token) < 32 && env.UIEnabled():
		slog.Info("no API token: the API answers only the web interface's session")
	case len(token) < 32:
		slog.Warn("no API token of at least 32 characters: only /core/health answers", "core_mode", env.CoreMode)
	}

	var emitter events.Emitter = events.Log{}
	var sender *events.Sender
	if env.CoreMode && env.CoreURL != "" {
		sender = events.NewSender(env.CoreURL, env.CoreToken)
		emitter = sender
	}

	paths := chrony.NewPaths(env.DataDir, env.RunDir)
	// The run directory holds chronyd's command socket and must not be more open than 0770;
	// tmp below it holds the probes' directories, which chronyd enters as its own user.
	if err := os.MkdirAll(env.RunDir, 0o750); err != nil {
		return err
	}
	var mon *monitor.Monitor
	var prober api.Prober
	if env.Demo {
		// every backend a fake: no chronyd or chronyc, no ip/arping, no DNS, no source test
		mon, err = monitor.New(monitor.Options{
			Store: st, Net: demo.NewNet(), Chrony: chrony.Client{R: &demo.Chronyc{Store: st, Start: start}},
			Paths: paths, Events: emitter, Resolve: demo.Resolve,
		})
		if err != nil {
			return err
		}
		mon.SetProc(&demo.Proc{Began: start, Prepare: mon.Prepare})
		prober = demo.Prober{}
	} else {
		chronyUserName, chown := chronyUser()
		leap := ""
		if _, err := os.Stat(chrony.LeapSecList); err == nil {
			leap = chrony.LeapSecList
		}
		cc := chrony.Client{R: chrony.Chronyc{Bin: env.Chronyc, Socket: paths.Socket()}}
		mon, err = monitor.New(monitor.Options{
			Store: st, Net: netcfg.NewSystem(), Chrony: cc, Paths: paths, Events: emitter,
			DefaultIP: env.DefaultIP, LeapList: leap, Chown: chown,
		})
		if err != nil {
			return err
		}
		sup := &chrony.Supervisor{Bin: env.Chronyd, User: chronyUserName, Conf: paths.Conf,
			Prepare: mon.Prepare, Args: mon.ChronydArgs, OnExit: mon.OnExit}
		mon.SetProc(sup)
		tmp := filepath.Join(env.RunDir, "tmp")
		if err := os.MkdirAll(tmp, 0o755); err != nil {
			return err
		}
		prober = chrony.Prober{Bin: env.Chronyd, User: chronyUserName, TempDir: tmp, Chown: chown}
	}

	deps := api.Deps{Version: version, CoreMode: env.CoreMode, Token: token, Store: st,
		Monitor: mon, Prober: prober}
	var handler http.Handler
	if env.UIEnabled() {
		// the own web interface (README „Eigenständig mit Oberfläche“): the API also takes its session
		sessions := web.NewSessions(nil)
		// sessions with „Angemeldet bleiben“ outlast a restart until user or password change; not in
		// the demo, whose directory is gone after the stop anyway
		if !env.Demo {
			if err := sessions.Persist(filepath.Join(env.DataDir, "ui-sessions.json"),
				web.Credential(env.UIUser, env.UIPassword, env.UIPasswordHash)); err != nil {
				slog.Warn("web: remembered sessions not loaded", "error", err)
			}
		}
		deps.Session = sessions
		ui, err := web.New(web.Config{Version: version, User: env.UIUser, Password: env.UIPassword,
			PasswordHash: env.UIPasswordHash, URL: env.UIURL, DataDir: env.DataDir, TrustedProxies: env.TrustedProxies,
			API: api.New(deps), Sessions: sessions, Demo: env.Demo})
		if err != nil {
			return err
		}
		handler = ui
		slog.Info("web interface on", "user", env.UIUser)
	} else {
		handler = api.New(deps)
	}
	if env.Demo {
		handler = demo.ReadOnly(handler) // in front of everything: visitors change nothing
	}
	srv := &http.Server{
		Addr: env.Listen, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 90 * time.Second, IdleTimeout: 120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	done := make(chan struct{})
	go func() { mon.Run(ctx); close(done) }()
	if sender != nil {
		go sender.Run(ctx)
	}
	errc := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", env.Listen, "version", version, "core_mode", env.CoreMode)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	select {
	case <-ctx.Done():
	case err := <-errc:
		stop()
		<-done
		mon.Shutdown(context.Background())
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	<-done
	mon.Shutdown(shutdownCtx)
	_ = st.Checkpoint()
	return nil
}

// Command judged is Codeatrophy's sandboxed code runner. It is configured
// through the environment; see docs/judge-engine.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"codeatrophy/judged/api"
	"codeatrophy/judged/engine"
	"codeatrophy/judged/language"
	"codeatrophy/judged/sandbox"
)

// jailOwner owns a request's directory: the jail's user outside its
// namespace.
const jailOwner = 65534

func get(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("judged stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	token := os.Getenv("JUDGED_TOKEN")
	if len(token) < 16 {
		return errors.New("JUDGED_TOKEN must be set, at least 16 characters")
	}
	slots := runtime.NumCPU()
	if v := os.Getenv("JUDGED_SLOTS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return fmt.Errorf("JUDGED_SLOTS: a number of at least 1")
		}
		slots = n
	}
	langs, problems, err := language.LoadAll(get("JUDGED_LANGUAGES_DIR", "/opt/judged/languages"))
	if err != nil {
		return err
	}
	for _, p := range problems {
		log.Warn("language left out", "dir", p.Dir, "error", p.Err)
	}
	if len(langs) == 0 {
		return errors.New("no languages to offer")
	}
	cg := &sandbox.Cgroups{Root: get("JUDGED_CGROUP", "/sys/fs/cgroup")}
	if err := cg.Setup(); err != nil {
		return err
	}
	work := get("JUDGED_WORK_DIR", "/var/lib/judged")
	if err := os.MkdirAll(work, 0o711); err != nil {
		return err
	}
	jail := &sandbox.NSJail{Binary: get("JUDGED_NSJAIL", "/usr/local/bin/nsjail"), Cgroups: cg}
	eng := engine.New(langs, jail, work, jailOwner, slots)
	srv := &http.Server{
		Addr:              get("JUDGED_ADDR", ":8090"),
		Handler:           (&api.Server{Engine: eng, Token: token, Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	ids := make([]string, 0, len(langs))
	for _, l := range language.Sorted(langs) {
		ids = append(ids, l.ID)
	}
	log.Info("judged listening", "addr", srv.Addr, "slots", slots, "languages", ids)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

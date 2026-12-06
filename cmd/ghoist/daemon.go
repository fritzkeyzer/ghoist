//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"
)

// app is a config entry: a ghoist command line, run in dir. With every or cron
// it is a job, run once at each scheduled time.
type app struct {
	Name  string        `json:"name,omitempty"` // passed as -name
	Dir   string        `json:"dir"`
	Args  []string      `json:"args"`
	Every string        `json:"every,omitempty"` // a Go duration, run at every multiple since midnight UTC
	Cron  string        `json:"cron,omitempty"`  // a cron spec, in the daemon's time zone
	sched cron.Schedule // parsed Every or Cron; nil for a long-running app
}

// every runs at every multiple of an interval since midnight UTC.
type every time.Duration

func (d every) Next(t time.Time) time.Time {
	return t.Truncate(time.Duration(d)).Add(time.Duration(d))
}

// daemon runs a ghoist child per app listed in a config file, rereads the file
// every second, and stops and starts children as entries are removed, added or
// changed. A child that exits is restarted, unless it is a job. One daemon runs
// per user.
func daemon(args []string) {
	fs := flag.NewFlagSet("ghoist daemon", flag.ExitOnError)
	config := fs.String("config", "ghoist.json", `JSON list of apps, dir relative to the file: [{"dir": "api", "args": ["./cmd/server", "--", "-addr", ":8080"]}]`)
	logDir := fs.String("logs", "", "pass -logs to every app, and log the daemon to logs_ghoist.txt there")
	fs.Parse(args)
	term := termLog(&prefixWriter{w: os.Stderr, p: []byte("daemon | ")})

	*config, _ = filepath.Abs(*config)
	if *logDir != "" {
		*logDir, _ = filepath.Abs(*logDir) // children run elsewhere
		f, err := hostLog(*logDir, "daemon", term)
		if err != nil {
			fatal(err)
		}
		defer f.Close()
	}

	cache, err := os.UserCacheDir()
	if err != nil {
		fatal(err)
	}
	root := filepath.Join(cache, "ghoist")
	if err := os.MkdirAll(root, 0o755); err != nil {
		fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(root, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		fatal(err)
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		fatal(errors.New("another ghoist daemon is running"))
	}
	self, err := os.Executable()
	if err != nil {
		fatal(err)
	}

	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
	ctx, stop := signal.NotifyContext(context.Background(), sigs...)
	defer stop()

	type child struct {
		name    string
		p       *proc // nil if it failed to start
		backoff time.Duration
		retry   time.Time // earliest restart, or a job's next run
	}
	children := map[string]*child{}
	var want map[string]app // nil until the config first parses
	var cfg []byte
	var cfgErr string
	tick := time.NewTicker(time.Second)
	for {
		b, err := os.ReadFile(*config)
		if err == nil && !bytes.Equal(b, cfg) {
			cfg = b
			var apps map[string]app
			if apps, err = parseConfig(b, filepath.Dir(*config)); err == nil {
				want = apps
				slog.Info("config loaded", "apps", len(apps))
			}
		}
		// A bad config keeps the apps running as they are.
		if err != nil && err.Error() != cfgErr {
			slog.Error("config", "err", err)
		}
		cfgErr = ""
		if err != nil {
			cfgErr = err.Error()
		}

		// Stop before starting, so a changed app frees its port first.
		var stopping []*proc
		for k, c := range children {
			if _, ok := want[k]; !ok {
				slog.Info("stopping app", "app", c.name)
				if c.p.running() {
					syscall.Kill(c.p.pid, syscall.SIGTERM) // ghoist stops its app, honouring -grace
					stopping = append(stopping, c.p)
				}
				delete(children, k)
			}
		}
		for _, p := range stopping {
			<-p.done
		}
		for k, a := range want {
			var nextRun time.Time
			if a.sched != nil {
				nextRun = a.sched.Next(time.Now())
			}
			c := children[k]
			if c == nil {
				c = &child{name: a.Name}
				if c.name == "" {
					c.name = strings.Join(a.Args, " ")
				}
				children[k] = c
				if a.sched != nil {
					c.retry = nextRun
				}
			}
			if time.Now().Before(c.retry) {
				continue
			}
			if c.p.running() {
				if a.sched != nil {
					slog.Warn("job still running, skipping a run", "app", c.name)
					c.retry = nextRun
				}
				continue
			}
			flags := []string{"-prefix"}
			if a.Name != "" {
				flags = append(flags, "-name", a.Name)
			}
			if a.sched != nil {
				flags = append(flags, "-watch=false", "-keepalive=false")
				c.retry = nextRun
			} else {
				// Like ghoist's keepalive: the delay doubles from 1s while the
				// child keeps dying within maxBackoff of starting.
				if c.p != nil && c.p.uptime >= maxBackoff {
					c.backoff = 0
				}
				c.backoff = min(max(2*c.backoff, time.Second), maxBackoff)
				c.retry = time.Now().Add(c.backoff)
			}
			slog.Info("starting app", "app", c.name)
			// An app's own flags come later and win.
			args := append(flags, a.Args...)
			if *logDir != "" {
				args = append([]string{"-logs", *logDir}, args...)
			}
			var err error
			if c.p, err = start(self, args, a.Dir, os.Stdout, os.Stderr); err != nil {
				slog.Error("start", "app", c.name, "err", err)
			}
		}

		select {
		case <-tick.C:
		case <-ctx.Done():
			// Each ghoist stops its app. A second signal is passed on, so they
			// skip the grace period.
			force := make(chan os.Signal, 1)
			signal.Notify(force, sigs...)
			stop()
			term := func() {
				for _, c := range children {
					if c.p.running() {
						syscall.Kill(c.p.pid, syscall.SIGTERM)
					}
				}
			}
			term()
			go func() { <-force; term() }()
			for _, c := range children {
				if c.p != nil {
					<-c.p.done
				}
			}
			return
		}
	}
}

// parseConfig parses a config, resolving dirs against base, and keys each app
// by its contents, so an edited entry is a new app.
func parseConfig(b []byte, base string) (map[string]app, error) {
	var apps []app
	if err := json.Unmarshal(b, &apps); err != nil {
		return nil, err
	}
	m := map[string]app{}
	for _, a := range apps {
		if !filepath.IsAbs(a.Dir) {
			a.Dir = filepath.Join(base, a.Dir)
		}
		switch {
		case strings.ContainsRune(a.Name, '/'):
			return nil, fmt.Errorf("name %q: must not contain /", a.Name)
		case a.Every != "" && a.Cron != "":
			return nil, errors.New("set every or cron, not both")
		case a.Every != "":
			d, err := time.ParseDuration(a.Every)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("every %q: want a positive duration like 15m", a.Every)
			}
			a.sched = every(d)
		case a.Cron != "":
			sched, err := cron.ParseStandard(a.Cron)
			if err != nil {
				return nil, fmt.Errorf("cron %q: %w", a.Cron, err)
			}
			a.sched = sched
		}
		k, _ := json.Marshal(a)
		m[string(k)] = a
	}
	return m, nil
}

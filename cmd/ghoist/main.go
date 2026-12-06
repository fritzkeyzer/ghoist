//go:build unix

// Ghoist builds, runs and live-reloads a Go program. Use it in place of go build.
//
//	ghoist [flags] [build args] [-- app args]
//
// If the only build arg is an executable (a path, or a name on $PATH), ghoist
// runs it instead of building, and restarts it only when that file changes.
//
// ghoist daemon runs a ghoist per app listed in a config file, see daemon.
// ghoist install runs the daemon as a launchd or systemd service, see install.
//
// Build args go to go build and go list. To pass go build flags, put a -- after
// ghoist's own flags:
//
//	ghoist ./cmd/server -- -addr :8080
//	ghoist -debounce 0 -cooldown 2s -- -tags dev ./cmd/server -- -addr :8080
//
// Before each build ghoist runs go generate with the same build args, so
// //go:generate directives in the built package rerun on every change. Disable
// with -generate=false.
//
// Ghoist watches the source dirs of every non-std dependency outside the module
// cache. A change rebuilds once the dirs have been quiet for the debounce; with
// -debounce 0 it rebuilds immediately. Changes within the cooldown of the last
// change-triggered rebuild are batched into one rebuild when it ends. It also rebuilds every poll interval
// regardless. The app is restarted only when the build succeeds and the binary
// differs from the one running. If the app exits on its own it is restarted,
// with a backoff while it keeps dying quickly.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lmittmann/tint"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "daemon":
			daemon(os.Args[2:])
			return
		case "install":
			install(os.Args[2:])
			return
		case "uninstall":
			uninstall()
			return
		}
	}
	debounce := flag.Duration("debounce", 5*time.Second, "wait for no changes this long before rebuilding (0 rebuilds immediately)")
	cooldown := flag.Duration("cooldown", 5*time.Second, "minimum time between change-triggered rebuilds")
	poll := flag.Duration("poll", 2*time.Minute, "rebuild interval, regardless of changes (Go builds only)")
	grace := flag.Duration("grace", 30*time.Second, "wait after SIGTERM before SIGKILL")
	generate := flag.Bool("generate", true, "run go generate before each build")
	watch := flag.Bool("watch", true, "rebuild on changes and every poll interval; false builds once")
	keepAlive := flag.Bool("keepalive", true, "restart the app if it exits, with backoff")
	logDir := flag.String("logs", "", "also write logs to this dir: ghoist's to logs_ghoist.txt, the app's to a new file per run")
	nameFlag := flag.String("name", "", "app name, in the binary, log files and -prefix (default: the package dir or binary name)")
	prefix := flag.Bool("prefix", false, "start every terminal line, ghoist's and the app's, with the app name (ghoist daemon sets this)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: ghoist [flags] [build args | binary] [-- app args]\n       ghoist daemon [-config ghoist.json] [-logs dir]\n       ghoist install [daemon flags]\n       ghoist uninstall")
		flag.PrintDefaults()
	}
	flag.Parse()

	buildArgs, appArgs := splitArgs(flag.Args())
	prebuilt := binary(buildArgs)
	name := *nameFlag
	switch {
	case strings.ContainsRune(name, '/'):
		fatal(errors.New("-name must not contain /"))
	case name != "":
	case prebuilt != "":
		name = filepath.Base(prebuilt)
	default:
		name = appName(buildArgs)
	}

	stdout, stderr := io.Writer(os.Stdout), io.Writer(os.Stderr)
	if *prefix {
		stdout, stderr = &prefixWriter{w: os.Stdout, p: []byte(name + " | ")}, &prefixWriter{w: os.Stderr, p: []byte(name + " | ")}
	}
	term := termLog(stderr)
	if *logDir != "" {
		closeLogs, err := openLogs(*logDir, name, term, &stdout, &stderr)
		if err != nil {
			fatal(err)
		}
		defer closeLogs()
	}
	// A bare word that go list doesn't know is a command: say so, rather than
	// leave go build to fail with "package x is not in std".
	if w := append(buildArgs, "")[0]; prebuilt == "" && w != "" && !strings.ContainsAny(w, "./") && w[0] != '-' &&
		exec.Command("go", append([]string{"list"}, buildArgs...)...).Run() != nil {
		if _, err := exec.LookPath(w); err == nil {
			fatal(fmt.Errorf("%s is a command, not a Go package: put its args after --, as in ghoist %s -- %s", w, w, strings.Join(buildArgs[1:], " ")))
		}
		fatal(fmt.Errorf("%s is neither a Go package nor a command on $PATH=%s", w, os.Getenv("PATH")))
	}

	cache, err := os.UserCacheDir()
	if err != nil {
		fatal(err)
	}
	root := filepath.Join(cache, "ghoist")
	// Remove run dirs left by ghoists that died without cleaning up (SIGKILL).
	old, _ := filepath.Glob(filepath.Join(root, "run-*"))
	for _, d := range old {
		pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(d), "run-"))
		if err != nil || syscall.Kill(pid, 0) == syscall.ESRCH {
			os.RemoveAll(d)
		}
	}
	dir := filepath.Join(root, fmt.Sprintf("run-%d", os.Getpid()))
	os.RemoveAll(dir) // stale, from a reused pid
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fatal(err)
	}
	defer os.RemoveAll(dir)

	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}
	ctx, stop := signal.NotifyContext(context.Background(), sigs...)
	defer stop()

	g := &ghoist{ctx: ctx, dir: dir, name: name, prebuilt: prebuilt, buildArgs: buildArgs, appArgs: appArgs, grace: *grace, generate: *generate, stdout: stdout, stderr: stderr}
	g.rebuild("start")

	tick := time.NewTicker(500 * time.Millisecond)
	repoll := time.NewTicker(*poll)
	if !*watch || prebuilt != "" {
		repoll.Stop()
	}
	var last time.Time    // last change-triggered rebuild
	var changed time.Time // last detected change
	pending := false
	for {
		select {
		case <-ctx.Done():
			// A second signal skips the grace period.
			force := make(chan os.Signal, 1)
			signal.Notify(force, sigs...)
			stop()
			g.app.stop(g.grace, force)
			return
		case <-repoll.C:
			g.rebuild("poll")
		case now := <-tick.C:
			if !*watch {
				// pending stays false, so only keepAlive runs.
			} else if f := fingerprint(g.dirs); f != g.fp {
				if wait := max(*debounce, *cooldown-now.Sub(last)); !pending && wait > 0 {
					slog.Info("change detected", "rebuild_in", wait.Round(time.Second))
				}
				g.fp, pending, changed = f, true, now
			}
			if pending && now.Sub(changed) >= *debounce && now.Sub(last) >= *cooldown {
				pending, last = false, now
				g.rebuild("change")
			}
			if *keepAlive {
				g.keepAlive()
			} else if !*watch && !g.app.running() {
				return // nothing left to do: a one-off run, as ghoist daemon jobs are
			}
		}
	}
}

// termLog logs to w, in colour if stderr is a terminal, and returns the handler.
func termLog(w io.Writer) slog.Handler {
	fi, _ := os.Stderr.Stat()
	term := tint.NewHandler(w, &tint.Options{TimeFormat: time.TimeOnly, NoColor: fi == nil || fi.Mode()&os.ModeCharDevice == 0})
	slog.SetDefault(slog.New(term))
	return term
}

// hostLog also logs to dir/logs_ghoist.txt, shared by every run, so each line
// is dated and tagged with name. The file gets plain text.
func hostLog(dir, name string, term slog.Handler) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "logs_ghoist.txt"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	file := slog.NewTextHandler(f, nil).WithAttrs([]slog.Attr{slog.String("app", name)})
	slog.SetDefault(slog.New(slog.NewMultiHandler(term, file)))
	return f, nil
}

// openLogs sets up hostLog and tees stdout and stderr, which the app writes to,
// into a new file per run.
func openLogs(dir, name string, term slog.Handler, stdout, stderr *io.Writer) (close func(), err error) {
	host, err := hostLog(dir, name, term)
	if err != nil {
		return nil, err
	}
	app, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("log_%s_%s.txt", time.Now().Format("2006-01-02T15-04-05"), name)), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		host.Close()
		return nil, err
	}
	slog.Info("app output", "file", app.Name())
	*stdout, *stderr = io.MultiWriter(*stdout, app), io.MultiWriter(*stderr, app)
	return func() { app.Close(); host.Close() }, nil
}

// appName names the built package after its dir, see slug.
func appName(buildArgs []string) string {
	out, err := exec.Command("go", append([]string{"list", "-f", "{{.Dir}}"}, buildArgs...)...).Output()
	if err != nil || len(out) == 0 {
		return "app"
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return slug(first)
}

// prefixWriter writes p at the start of every line. It is safe for concurrent
// use, as ghoist and the app share stderr.
type prefixWriter struct {
	mu  sync.Mutex
	w   io.Writer
	p   []byte
	mid bool // within a line
}

func (pw *prefixWriter) Write(b []byte) (int, error) {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	var out []byte
	for rest := b; len(rest) > 0; {
		if !pw.mid {
			out = append(out, pw.p...)
		}
		i := bytes.IndexByte(rest, '\n') + 1
		if i == 0 {
			i = len(rest)
		}
		out = append(out, rest[:i]...)
		pw.mid = rest[i-1] != '\n'
		rest = rest[i:]
	}
	if _, err := pw.w.Write(out); err != nil {
		return 0, err
	}
	return len(b), nil
}

// binary returns the path of args' only arg if it is an executable file, else "".
func binary(args []string) string {
	if len(args) != 1 {
		return ""
	}
	path, _ := exec.LookPath(args[0])
	return path
}

// slug returns the last of dir's final three elements that isn't a generic
// command folder like cmd or main, or else the last element.
func slug(dir string) string {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(dir)), "/")
	for i := len(parts) - 1; i >= max(0, len(parts)-3); i-- {
		if p := parts[i]; p != "" && p != "cmd" && p != "main" {
			return p
		}
	}
	return parts[len(parts)-1]
}

func fatal(err error) {
	slog.Error(err.Error())
	os.Exit(1)
}

// splitArgs splits args at the first "--" into build and app args.
func splitArgs(args []string) (build, app []string) {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i], args[i+1:]
	}
	return args, nil
}

type ghoist struct {
	ctx       context.Context // cancelled on shutdown
	dir       string
	name      string // binary name prefix, shown in process monitors
	prebuilt  string // binary to run instead of building, if set
	buildArgs []string
	appArgs   []string
	grace     time.Duration
	generate  bool
	stdout    io.Writer // for the app
	stderr    io.Writer

	dirs     []string // source dirs to watch, or the prebuilt binary
	fp       uint64   // fingerprint of dirs, taken before the last build
	bin      string   // running binary
	hash     string   // of the running binary
	app      *proc
	buildErr string        // last build error, to avoid repeating it
	backoff  time.Duration // between restarts of the same binary
	retry    time.Time     // earliest next restart of the same binary
}

const maxBackoff = 30 * time.Second

// rebuild generates and builds the app and, if the binary changed, swaps the
// running process.
func (g *ghoist) rebuild(reason string) {
	t0 := time.Now()
	// A prebuilt binary runs in place: macOS kills copies of signed system
	// binaries like /bin/sh.
	next := g.prebuilt
	if next == "" {
		next = filepath.Join(g.dir, "next")
	}
	if err := g.build(next); err != nil {
		if g.ctx.Err() != nil {
			return // interrupted by shutdown
		}
		if msg := err.Error(); msg != g.buildErr {
			g.buildErr = msg
			slog.Error("build failed (" + reason + "):\n" + err.Error())
		} else if reason != "poll" {
			slog.Warn("build still failing", "reason", reason)
		}
		return
	}
	g.buildErr = ""
	took := time.Since(t0).Round(time.Millisecond)

	hash, err := hashFile(next)
	if err != nil {
		slog.Error("hash", "err", err)
		return
	}
	if hash == g.hash {
		if reason != "poll" {
			slog.Info("build unchanged", "reason", reason, "took", took)
		}
		if next != g.prebuilt {
			os.Remove(next)
		}
		// A change may have fixed whatever killed the app (config, .env), so
		// don't make it wait out the backoff.
		if reason != "poll" && !g.app.running() {
			g.run(true)
		}
		return
	}
	bin := next
	if next != g.prebuilt {
		bin = filepath.Join(g.dir, g.name+"-"+hash[:6])
		if err := os.Rename(next, bin); err != nil {
			slog.Error("build", "err", err)
			return
		}
	}
	slog.Info("built", "bin", filepath.Base(bin), "reason", reason, "took", took, "dirs", len(g.dirs))

	old := g.bin
	g.bin, g.hash = bin, hash
	g.run(true)
	if old != "" && old != g.prebuilt {
		os.Remove(old)
	}
}

// build generates and builds the app to next, and fingerprints the dirs to
// watch. A prebuilt binary is only watched: the file itself, so a command
// that hot-reloads on its own (pnpm dev) is never restarted under it.
func (g *ghoist) build(next string) error {
	if g.prebuilt != "" {
		g.dirs = []string{g.prebuilt}
		g.fp = fingerprint(g.dirs)
		return nil
	}
	var err error
	if g.generate {
		err = goCmd(g.ctx, append([]string{"generate"}, g.buildArgs...)...)
	}
	if dirs, err := deps(g.buildArgs); err != nil {
		slog.Error("list deps", "err", err)
	} else {
		g.dirs = dirs
	}
	// Fingerprint after generating, so generated files don't trigger another
	// rebuild, but before building, so edits made during the build do.
	g.fp = fingerprint(g.dirs)
	if err != nil {
		return err
	}
	return goCmd(g.ctx, append([]string{"build", "-o", next}, g.buildArgs...)...)
}

// keepAlive restarts the app if it is not running and the backoff has passed.
func (g *ghoist) keepAlive() {
	if g.bin == "" || g.app.running() || time.Now().Before(g.retry) {
		return
	}
	slog.Info("restarting app")
	g.run(false)
}

// run stops the app if running and starts g.bin. A fresh run resets the
// backoff; otherwise it doubles while the app keeps dying within maxBackoff.
func (g *ghoist) run(fresh bool) {
	if g.app != nil {
		g.app.stop(g.grace, nil)
	}
	if fresh || g.app != nil && g.app.uptime >= maxBackoff {
		g.backoff = time.Second
	} else {
		g.backoff = min(2*g.backoff, maxBackoff)
	}
	g.retry = time.Now().Add(g.backoff)
	var err error
	if g.app, err = start(g.bin, g.appArgs, "", g.stdout, g.stderr); err != nil {
		slog.Error("start", "err", err)
	}
}

// goCmd runs the go command, returning its output as the error on failure.
func goCmd(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "go", args...)
	if b, err := cmd.CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(string(b)))
	}
	return nil
}

// deps returns the sorted source dirs of every package the build depends on,
// excluding the standard library and the module cache.
func deps(buildArgs []string) ([]string, error) {
	modcache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		return nil, err
	}
	args := append([]string{"list", "-e", "-deps", "-json=Dir,Standard,EmbedFiles,Module"}, buildArgs...)
	out, err := exec.Command("go", args...).Output()
	if err != nil {
		return nil, err
	}

	ignore := strings.TrimSpace(string(modcache)) + string(filepath.Separator)
	dirs := map[string]bool{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg struct {
			Dir        string
			Standard   bool
			EmbedFiles []string
			Module     *struct {
				Main  bool
				GoMod string
			}
		}
		if err := dec.Decode(&pkg); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		if pkg.Standard || pkg.Dir == "" || strings.HasPrefix(pkg.Dir, ignore) {
			continue
		}
		dirs[pkg.Dir] = true
		for _, f := range pkg.EmbedFiles {
			dirs[filepath.Dir(filepath.Join(pkg.Dir, f))] = true
		}
		if pkg.Module != nil && pkg.Module.Main {
			dirs[filepath.Dir(pkg.Module.GoMod)] = true
		}
	}
	return slices.Sorted(maps.Keys(dirs)), nil
}

// fingerprint hashes the name, size and mtime of every entry in dirs, or of
// the file itself if one is not a dir. Dotfiles and editor backups (~) are
// ignored.
func fingerprint(dirs []string) uint64 {
	h := fnv.New64a()
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			if info, err := os.Stat(d); err == nil {
				fmt.Fprintln(h, d, info.Size(), info.ModTime().UnixNano())
			}
			continue
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(e.Name(), "~") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			fmt.Fprintln(h, d, e.Name(), info.Size(), info.ModTime().UnixNano())
		}
	}
	return h.Sum64()
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// proc is a running app. It gets its own process group, so ^C reaches ghoist
// only and stop signals the app along with any children it spawned. That also
// stops children holding a non-file stdout pipe open, which would block Wait.
type proc struct {
	pid    int
	done   chan struct{}
	uptime time.Duration // set before done is closed
}

// start runs bin in dir ("" for the current dir).
func start(bin string, args []string, dir string, stdout, stderr io.Writer) (*proc, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{pid: cmd.Process.Pid, done: make(chan struct{})}
	slog.Info("started", "pid", p.pid)
	t0 := time.Now()
	go func() {
		cmd.Wait()
		p.uptime = time.Since(t0)
		slog.Warn("exited", "pid", p.pid, "state", cmd.ProcessState.String())
		close(p.done)
	}()
	return p, nil
}

func (p *proc) running() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// stop sends SIGTERM, then SIGKILL if the app is still running after grace or
// on a receive from force.
func (p *proc) stop(grace time.Duration, force <-chan os.Signal) {
	if !p.running() {
		return
	}
	slog.Info("stopping", "pid", p.pid)
	syscall.Kill(-p.pid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(grace):
		slog.Warn("still running, killing", "pid", p.pid, "grace", grace)
		syscall.Kill(-p.pid, syscall.SIGKILL)
		<-p.done
	case <-force:
		slog.Warn("killing", "pid", p.pid)
		syscall.Kill(-p.pid, syscall.SIGKILL)
		<-p.done
	}
}

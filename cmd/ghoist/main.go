// Ghoist builds, runs and live-reloads a Go program. Use it in place of go build.
//
//	ghoist [flags] [build args] [-- app args]
//
// Build args go to go build and go list. To pass go build flags, put a -- after
// ghoist's own flags:
//
//	ghoist ./cmd/server -- -addr :8080
//	ghoist -idle 2s -- -tags dev ./cmd/server -- -addr :8080
//
// Ghoist watches the source dirs of every non-std dependency outside the module
// cache. Once changes have settled for the idle period, or every poll interval
// regardless, it rebuilds. The app is restarted only when the build succeeds and
// the binary differs from the one running.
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
	"log"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func main() {
	idle := flag.Duration("idle", 10*time.Second, "quiet period after a change before rebuilding")
	poll := flag.Duration("poll", 2*time.Minute, "rebuild interval, regardless of changes")
	grace := flag.Duration("grace", 5*time.Second, "wait after SIGTERM before SIGKILL")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: ghoist [flags] [build args] [-- app args]")
		flag.PrintDefaults()
	}
	flag.Parse()
	log.SetFlags(log.Ltime)
	log.SetPrefix("ghoist: ")

	buildArgs, appArgs := splitArgs(flag.Args())

	cache, err := os.UserCacheDir()
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cache, "ghoist"), 0o755); err != nil {
		log.Fatal(err)
	}
	dir, err := os.MkdirTemp(filepath.Join(cache, "ghoist"), "run-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	g := &ghoist{dir: dir, buildArgs: buildArgs, appArgs: appArgs, grace: *grace}
	g.rebuild("start")

	tick := time.NewTicker(time.Second)
	repoll := time.NewTicker(*poll)
	fp := fingerprint(g.dirs)
	var changed time.Time
	for {
		select {
		case <-ctx.Done():
			stop() // a second ^C kills ghoist outright
			if g.app != nil {
				g.app.stop(g.grace)
			}
			return
		case <-repoll.C:
			g.rebuild("poll")
		case now := <-tick.C:
			if f := fingerprint(g.dirs); f != fp {
				if changed.IsZero() {
					log.Printf("change detected, rebuilding after %s idle", *idle)
				}
				fp, changed = f, now
				continue
			}
			if !changed.IsZero() && now.Sub(changed) >= *idle {
				changed = time.Time{}
				g.rebuild("change")
				fp = fingerprint(g.dirs)
			}
		}
	}
}

// splitArgs splits args at the first "--" into build and app args.
func splitArgs(args []string) (build, app []string) {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i], args[i+1:]
	}
	return args, nil
}

type ghoist struct {
	dir       string
	buildArgs []string
	appArgs   []string
	grace     time.Duration

	dirs []string // source dirs to watch
	bin  string   // running binary
	hash string   // of the running binary
	app  *proc
}

// rebuild builds the app and, if the binary changed, swaps the running process.
func (g *ghoist) rebuild(reason string) {
	if dirs, err := deps(g.buildArgs); err != nil {
		log.Printf("list deps: %v", err)
	} else {
		g.dirs = dirs
	}

	t0 := time.Now()
	next := filepath.Join(g.dir, "next")
	if err := build(next, g.buildArgs); err != nil {
		log.Printf("build failed (%s):\n%v", reason, err)
		return
	}
	took := time.Since(t0).Round(time.Millisecond)

	hash, err := hashFile(next)
	if err != nil {
		log.Printf("hash: %v", err)
		return
	}
	if hash == g.hash {
		if reason != "poll" {
			log.Printf("build unchanged (%s, %s)", reason, took)
		}
		os.Remove(next)
		return
	}
	bin := filepath.Join(g.dir, hash[:12])
	if err := os.Rename(next, bin); err != nil {
		log.Printf("build: %v", err)
		return
	}
	log.Printf("built %s (%s, %s, watching %d dirs)", hash[:12], reason, took, len(g.dirs))

	if g.app != nil {
		g.app.stop(g.grace)
		os.Remove(g.bin)
	}
	g.bin, g.hash = bin, hash
	g.app, err = start(bin, g.appArgs)
	if err != nil {
		log.Printf("start: %v", err)
	}
}

// build runs go build, returning its output as the error on failure.
func build(out string, args []string) error {
	cmd := exec.Command("go", append([]string{"build", "-o", out}, args...)...)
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

// fingerprint hashes the name, size and mtime of every entry in dirs.
// Dotfiles and editor backups (~) are ignored.
func fingerprint(dirs []string) uint64 {
	h := fnv.New64a()
	for _, d := range dirs {
		entries, _ := os.ReadDir(d)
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
// only and stop signals the app along with any children it spawned.
type proc struct {
	pid  int
	done chan struct{}
}

func start(bin string, args []string) (*proc, error) {
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{pid: cmd.Process.Pid, done: make(chan struct{})}
	log.Printf("started pid %d", p.pid)
	go func() {
		cmd.Wait()
		log.Printf("pid %d exited: %v", p.pid, cmd.ProcessState)
		close(p.done)
	}()
	return p, nil
}

// stop sends SIGTERM, then SIGKILL if the app is still running after grace.
func (p *proc) stop(grace time.Duration) {
	select {
	case <-p.done:
		return
	default:
	}
	log.Printf("stopping pid %d", p.pid)
	syscall.Kill(-p.pid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(grace):
		log.Printf("pid %d still running after %s, killing", p.pid, grace)
		syscall.Kill(-p.pid, syscall.SIGKILL)
		<-p.done
	}
}

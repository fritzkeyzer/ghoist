//go:build unix

package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// service is how the OS runs ghoist daemon: a unit file, and the commands that
// start and stop it.
type service struct {
	file, unit  string
	start, stop [][]string
}

// newService returns the service that runs argv in dir with PATH set to path:
// a launchd agent on macOS, started at login, or a systemd user unit on Linux,
// started at boot. Both restart the daemon if it dies.
func newService(argv []string, dir, path string) (service, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return service{}, err
	}
	switch runtime.GOOS {
	case "darwin":
		domain := "gui/" + strconv.Itoa(os.Getuid())
		file := filepath.Join(home, "Library/LaunchAgents/ghoist.plist")
		return service{
			file:  file,
			unit:  launchdPlist(argv, dir, path, filepath.Join(home, "Library/Logs/ghoist.log")),
			start: [][]string{{"launchctl", "bootstrap", domain, file}},
			stop:  [][]string{{"launchctl", "bootout", domain + "/ghoist"}},
		}, nil
	case "linux":
		cfg, err := os.UserConfigDir()
		if err != nil {
			return service{}, err
		}
		return service{
			file: filepath.Join(cfg, "systemd/user/ghoist.service"),
			unit: systemdUnit(argv, dir, path),
			start: [][]string{
				{"systemctl", "--user", "daemon-reload"},
				{"systemctl", "--user", "enable", "--now", "ghoist"},
				{"loginctl", "enable-linger"}, // start at boot, not at login
			},
			stop: [][]string{{"systemctl", "--user", "disable", "--now", "ghoist"}},
		}, nil
	}
	return service{}, fmt.Errorf("install: unsupported on %s", runtime.GOOS)
}

// install writes and starts a service running ghoist daemon with args, in the
// current dir with the current PATH, so paths and commands resolve as here.
// Run it again to change args: it replaces the service.
func install(args []string) {
	self, err := os.Executable()
	if err != nil {
		fatal(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		fatal(err)
	}
	s, err := newService(append([]string{self, "daemon"}, args...), dir, os.Getenv("PATH"))
	if err != nil {
		fatal(err)
	}
	if _, err := os.Stat(s.file); err == nil {
		runAll(s.stop) // replace a previous install; it may already be stopped
	}
	if err := os.MkdirAll(filepath.Dir(s.file), 0o755); err != nil {
		fatal(err)
	}
	if err := os.WriteFile(s.file, []byte(s.unit), 0o644); err != nil {
		fatal(err)
	}
	if err := runAll(s.start); err != nil {
		fatal(err)
	}
	slog.Info("installed", "service", s.file, "dir", dir)
}

// uninstall stops the service and removes its file.
func uninstall() {
	s, err := newService(nil, "", "")
	if err != nil {
		fatal(err)
	}
	if err := runAll(s.stop); err != nil {
		slog.Warn("stop", "err", err)
	}
	if err := os.Remove(s.file); err != nil && !errors.Is(err, os.ErrNotExist) {
		fatal(err)
	}
	slog.Info("uninstalled", "service", s.file)
}

// runAll runs cmds in order, stopping at the first that fails.
func runAll(cmds [][]string) error {
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w: %s", strings.Join(c, " "), err, bytes.TrimSpace(out))
		}
	}
	return nil
}

func launchdPlist(argv []string, dir, path, logFile string) string {
	var args strings.Builder
	for _, a := range argv {
		fmt.Fprintf(&args, "\n\t\t<string>%s</string>", xmlEscape(a))
	}
	// ExitTimeOut leaves time for each app's -grace.
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>ghoist</string>
	<key>ProgramArguments</key>
	<array>%s
	</array>
	<key>WorkingDirectory</key><string>%s</string>
	<key>EnvironmentVariables</key>
	<dict><key>PATH</key><string>%s</string></dict>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ExitTimeOut</key><integer>90</integer>
	<key>StandardOutPath</key><string>%[4]s</string>
	<key>StandardErrorPath</key><string>%[4]s</string>
</dict>
</plist>
`, args.String(), xmlEscape(dir), xmlEscape(path), xmlEscape(logFile))
}

func xmlEscape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func systemdUnit(argv []string, dir, path string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = systemdQuote(a)
	}
	// KillMode=mixed signals only the daemon, which stops each ghoist, which
	// stops its app; everything left is killed after TimeoutStopSec (90s).
	return fmt.Sprintf(`[Unit]
Description=ghoist daemon

[Service]
ExecStart=%s
WorkingDirectory=%s
Environment=%s
Restart=always
RestartSec=5
KillMode=mixed

[Install]
WantedBy=default.target
`, strings.Join(q, " "), dir, systemdQuote("PATH="+path))
}

// systemdQuote quotes s as one word, with systemd's specifiers (%) and
// variables ($) left literal.
func systemdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)
	return `"` + r.Replace(s) + `"`
}

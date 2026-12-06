//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSplitArgs(t *testing.T) {
	for _, tc := range []struct {
		in, build, app []string
	}{
		{nil, nil, nil},
		{[]string{"./cmd/x"}, []string{"./cmd/x"}, nil},
		{[]string{"./cmd/x", "--", "-addr", ":80"}, []string{"./cmd/x"}, []string{"-addr", ":80"}},
		{[]string{"-tags", "dev", ".", "--", "a", "--", "b"}, []string{"-tags", "dev", "."}, []string{"a", "--", "b"}},
	} {
		build, app := splitArgs(tc.in)
		if !slices.Equal(build, tc.build) || !slices.Equal(app, tc.app) {
			t.Errorf("splitArgs(%q) = %q, %q; want %q, %q", tc.in, build, app, tc.build, tc.app)
		}
	}
}

func TestDeps(t *testing.T) {
	dirs, err := deps([]string{"."})
	if err != nil {
		t.Fatal(err)
	}
	here, _ := filepath.Abs(".")
	root := filepath.Dir(filepath.Dir(here))
	if !slices.Contains(dirs, here) || !slices.Contains(dirs, root) {
		t.Errorf("deps = %q, want %s and %s", dirs, here, root)
	}
	modcache, _ := exec.Command("go", "env", "GOMODCACHE").Output()
	for _, d := range dirs {
		if strings.HasPrefix(d, runtime.GOROOT()) || strings.HasPrefix(d, strings.TrimSpace(string(modcache))) {
			t.Errorf("deps includes std or module cache dir %s", d)
		}
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"/src/ghoist/cmd/ghoist": "ghoist",
		"/src/api/cmd":           "api",
		"/src/api/server/main":   "server",
		"/src/x/cmd/main":        "x",
		"/a/b/c/cmd/main/cmd":    "cmd",
		"/":                      "",
	} {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseConfig(t *testing.T) {
	apps, err := parseConfig([]byte(`[
		{"dir": "api", "args": ["./cmd/server"]},
		{"dir": "/srv/x", "args": ["/bin/x"]},
		{"dir": "api", "args": ["./cmd/server"]}
	]`), "/etc/ghoist")
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, a := range apps {
		dirs = append(dirs, a.Dir)
	}
	slices.Sort(dirs)
	if want := []string{"/etc/ghoist/api", "/srv/x"}; !slices.Equal(dirs, want) {
		t.Errorf("dirs = %q, want %q", dirs, want)
	}
	for _, bad := range []string{`{}`, `[{"every": "daily"}]`, `[{"every": "0s"}]`, `[{"cron": "61 * * * *"}]`, `[{"every": "1h", "cron": "@daily"}]`, `[{"name": "a/b"}]`} {
		if _, err := parseConfig([]byte(bad), "/"); err == nil {
			t.Errorf("parseConfig(%s): want error", bad)
		}
	}
}

func TestPrefixWriter(t *testing.T) {
	var b strings.Builder
	w := &prefixWriter{w: &b, p: []byte("x| ")}
	for _, s := range []string{"a\nb", "c\n", "\n", "d\ne\n"} {
		w.Write([]byte(s))
	}
	if want := "x| a\nx| bc\nx| \nx| d\nx| e\n"; b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
}

func TestSchedules(t *testing.T) {
	apps, err := parseConfig([]byte(`[{"every": "15m"}, {"cron": "30 3 * * *"}]`), "/")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 10, 7, 0, 0, time.UTC)
	got := map[string]time.Time{}
	for _, a := range apps {
		got[a.Every+a.Cron] = a.sched.Next(now)
	}
	if want := time.Date(2026, 1, 2, 10, 15, 0, 0, time.UTC); !got["15m"].Equal(want) {
		t.Errorf("every 15m: next = %v, want %v", got["15m"], want)
	}
	if want := time.Date(2026, 1, 3, 3, 30, 0, 0, time.UTC); !got["30 3 * * *"].Equal(want) {
		t.Errorf("cron: next = %v, want %v", got["30 3 * * *"], want)
	}
}

func TestSystemdQuote(t *testing.T) {
	for in, want := range map[string]string{
		"./cmd/x":            `"./cmd/x"`,
		`sh -c "echo $HOME"`: `"sh -c \"echo $$HOME\""`,
		`100% \o/`:           `"100%% \\o/"`,
	} {
		if got := systemdQuote(in); got != want {
			t.Errorf("systemdQuote(%q) = %s; want %s", in, got, want)
		}
	}
}

func TestFingerprintFile(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.WriteFile(bin, []byte("a"), 0o755)
	fp := fingerprint([]string{bin})
	os.WriteFile(filepath.Join(dir, "other"), []byte("x"), 0o644)
	if fingerprint([]string{bin}) != fp {
		t.Error("a sibling file changed the fingerprint")
	}
	os.WriteFile(bin, []byte("bb"), 0o755)
	if fingerprint([]string{bin}) == fp {
		t.Error("changing the file kept the fingerprint")
	}
}

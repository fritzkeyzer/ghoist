//go:build unix

package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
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

# ghoist

Live reload for Go apps. Use it in place of `go build`.

```sh
go install github.com/fritzkeyzer/ghoist/cmd/ghoist@latest

ghoist ./cmd/server -- -addr :8080
ghoist -debounce 0 -cooldown 2s -- -tags dev ./cmd/server -- -addr :8080
```

Ghoist builds your app, runs it, and watches the source dirs it depends on.
A change rebuilds once nothing else has changed for `-debounce` (default 5s, so a
burst of edits is one rebuild); `-debounce 0` rebuilds immediately. Changes during
the `-cooldown` (default 5s) after a rebuild are batched into one rebuild when it ends. It also rebuilds every `-poll` (default 2m).
The app is restarted only when the build succeeds and the binary changed:
SIGTERM first, then SIGKILL after `-grace` (default 5s).

## go generate

Before every build, ghoist runs `go generate` with the same build args
(`-generate=false` to skip). So prefer `//go:generate` directives for codegen:
then one command regenerates, rebuilds and restarts on every change.

Pin generators as Go tools (Go 1.24+) so `go tool` runs the right version:

```sh
go get -tool github.com/a-h/templ/cmd/templ
go get -tool github.com/sqlc-dev/sqlc/cmd/sqlc
```

Then add the directives to the package you build, e.g. `cmd/server/main.go`
(directives run in that package's dir):

```go
//go:generate go tool templ generate -path ../../web
//go:generate go tool sqlc generate -f ../../sqlc.yaml
package main
```

Ghoist only watches dirs your build depends on. Inputs that live elsewhere
(e.g. `.sql` files) are picked up by the `-poll` rebuild.

`-watch=false` builds once and never rebuilds; the app still restarts if it exits.

If the app exits on its own, it is restarted (`-keepalive`, default on). The delay
doubles from 1s up to 30s while it keeps dying within 30s of starting.

## Logs

`-logs dir` also writes logs to files, e.g. for agents to grep live and past runs:

- `dir/logs_ghoist.txt`: ghoist's own log, appended to by every run, each line
  dated and tagged with the app name.
- `dir/log_<timestamp>_<app>.txt`: the app's stdout and stderr, a new file per run.

Writes go straight to the file, so readers see them immediately. Don't point
`-logs` at a watched source dir (e.g. `.`): every write would count as a change.
Use a subdir like `logs`, or `.logs`. With `-logs`, the app's output goes through a pipe, so it
may stop printing colours.

Unix only (macOS, Linux, BSD).

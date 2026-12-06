# ghoist

Live reload for Go apps, and a small process host for running them on a server.

- **Dev:** use `ghoist` in place of `go build`. It builds, runs, and rebuilds and
  restarts your app on every change.
- **Host:** `ghoist daemon` runs a set of apps from one JSON file: binaries that
  restart when replaced, any other command, and cron jobs. Each app is restarted
  if it dies, and all logs land in one place. Point it at a Go repo and it doubles
  as a live-reloading preview environment. See [Daemon](#daemon).

```sh
go install github.com/fritzkeyzer/ghoist/cmd/ghoist@latest

ghoist ./cmd/server                 # like go build ./cmd/server, then run it
ghoist ./cmd/server -- -addr :8080  # args after -- go to your app
ghoist -debounce 0 ./cmd/server     # ghoist's own flags go first
```

Usage: `ghoist [flags] [build args] [-- app args]`. Build args starting with `-`
need a leading `--` so ghoist doesn't take them as its own flags:
`ghoist -- -tags dev ./cmd/server -- -addr :8080`.

Ghoist builds your app, runs it, and watches the source dirs it depends on.
A change rebuilds once nothing else has changed for `-debounce` (default 5s, so a
burst of edits is one rebuild); `-debounce 0` rebuilds immediately. Changes during
the `-cooldown` (default 5s) after a rebuild are batched into one rebuild when it ends. It also rebuilds every `-poll` (default 2m) when building Go source.
The app is restarted only when the build succeeds and the binary changed:
SIGTERM first, then SIGKILL after `-grace` (default 30s).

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
With `-keepalive=false` too, ghoist exits when the app does: a one-off run.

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

## Binaries

If the only build arg is an executable (a path, or a name on `$PATH`), ghoist runs
it instead of building. Ghoist watches only that file and restarts the command
when it changes; there's no `-poll`. So a command that hot-reloads on its own
(`pnpm -- dev`, `encore -- run`) runs undisturbed, restarted only if it exits or
the tool is upgraded:

```sh
ghoist ./bin/server -- -addr :8080
ghoist sh -- -c 'while sleep 5; do date; done'   # any shell command
```

## Daemon

`ghoist daemon` runs a ghoist per app in a config file, for hosting several apps:

```sh
ghoist daemon -config /srv/ghoist.json -logs /var/log/ghoist
```

A host with a frontend binary that CI copies to `/srv/bin/web`, Caddy in front,
some jobs, and a Go repo checked out at `/srv/api` as a preview environment:

```json
[
  {"name": "server", "dir": "api", "args": ["-debounce", "10s", "./cmd/server", "--", "-addr", ":8080"]},
  {"name": "worker", "dir": "api", "args": ["-grace", "1m", "--", "-tags", "preview", "./cmd/worker", "--", "-queue", "emails"]},
  {"name": "web",    "args": ["/srv/bin/web", "--", "-addr", ":3000"]},
  {"name": "caddy",  "args": ["-logs", "/var/log/caddy", "caddy", "--", "run", "--config", "/srv/Caddyfile"]},

  {"name": "pull",    "dir": "api", "args": ["git", "--", "pull", "--ff-only"], "every": "5m"},
  {"name": "backup",  "args": ["sh", "--", "-c", "pg_dump app | gzip > /srv/backups/$(date +%F).sql.gz"], "cron": "CRON_TZ=Europe/Amsterdam 0 3 * * *"},
  {"name": "report",  "dir": "api", "args": ["./cmd/report", "--", "-to", "team@example.com"], "cron": "30 7 * * 1-5"},
  {"name": "cleanup", "dir": "api", "args": ["./cmd/cleanup"], "every": "15m"}
]
```

- `server` and `worker` build from source and rebuild when the code changes;
  `-tags preview` goes to `go build`, so it comes after ghoist's own flags and a `--`.
- `pull` fetches the repo every 5 minutes, so pushed commits rebuild and restart
  `server` and `worker`.
- `web` restarts when CI replaces the binary; `caddy` is found on `$PATH` and logs
  to its own dir.
- `backup` runs at 03:00 Amsterdam time, `report` at 07:30 on weekdays, `cleanup`
  every quarter hour.
- `name` names the prefix and log files. It's optional: without it an app is named
  after its package dir or binary (`sh`, `git`).

Each entry's `args` is a ghoist command line, run in `dir` (relative to the config
file, default its dir). The file is reread every second: removed and edited entries
are stopped, new ones started, and a bad edit keeps everything running as is.
A child that dies is restarted, waiting longer each time while it keeps dying.

An entry with `every` or `cron` is a job: it runs once, as with
`-watch=false -keepalive=false`, at each scheduled time. A run still going when
the next is due skips that one.

- `"every": "15m"`: a Go duration, run at every multiple since midnight UTC
  (`24h` at midnight UTC, `15m` on the quarter hour).
- `"cron": "30 3 * * *"`: a standard 5-field cron spec, in the daemon's time zone,
  parsed by [robfig/cron](https://github.com/robfig/cron). `@daily`, `@hourly` and
  a `CRON_TZ=Europe/Berlin ` prefix work too.

Only one daemon runs per user.

### Install as a service

`ghoist install` runs `ghoist daemon` as a service that starts with the machine and
restarts if it dies. Its args go to `ghoist daemon`:

```sh
cd /srv && ghoist install -config ghoist.json -logs /var/log/ghoist
ghoist uninstall
```

The service runs in the current dir, with the current `$PATH` (so apps find `go`,
`caddy`, ...). Run `ghoist install` again to change its args.

- **macOS:** a launchd agent, `~/Library/LaunchAgents/ghoist.plist`, started at
  login. Output goes to `~/Library/Logs/ghoist.log`.
  `launchctl print gui/$(id -u)/ghoist` shows its state.
- **Linux:** a systemd user unit, `~/.config/systemd/user/ghoist.service`, with
  lingering on so it starts at boot. Output goes to journald:
  `journalctl --user -u ghoist -f`.

### Daemon logs

Every terminal line starts with the app's name (ghoist's `-prefix` flag), whether it
is ghoist's log or the app's own output, so one stream (a terminal, journald) shows all apps:

```
daemon | 09:00:00 INF config loaded apps=8
daemon | 09:00:00 INF starting app app=server
web    | 09:00:00 INF started pid=4243
caddy  | 09:00:00 INF started pid=4244
server | 09:00:02 INF built bin=server-3f9a1c reason=start took=1.8s dirs=14
server | 09:00:02 INF started pid=4245
server | listening on :8080
web    | 09:14:02 WRN exited pid=4243 state="exit status 1"
web    | 09:14:03 INF restarting app
cleanup | 09:15:00 INF started pid=4310
```

`-logs` is passed to every app, and the daemon logs there too, so the dir holds:

```
/var/log/ghoist/
  logs_ghoist.txt                            # every ghoist's log and the daemon's, tagged app=...
  log_2026-12-06T09-00-00_server.txt         # an app's output, one file per run
  log_2026-12-06T09-00-00_worker.txt
  log_2026-12-06T09-00-00_web.txt
  log_2026-12-06T09-15-00_cleanup.txt        # a job: a new file every run
  log_2026-12-07T03-00-00_backup.txt
  log_2026-12-07T07-30-00_report.txt
```

```sh
grep app=server /var/log/ghoist/logs_ghoist.txt   # one app's history across runs
tail -f /var/log/ghoist/log_*_worker.txt
```

An entry's own `-logs` wins over the daemon's, as `caddy`'s does above.

Unix only (macOS, Linux, BSD).

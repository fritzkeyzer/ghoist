# Changelog

## 2026-12-06

- A prebuilt binary or command is watched as one file, not its dir, and never polled.
- A command given as `ghoist pnpm dev`, or not on `$PATH`, fails with a clear error, not a go build one.
- Daemon logs name apps (`app=server`), not their JSON entry.
- `ghoist install` / `uninstall`: run the daemon as a launchd or systemd service.
- `ghoist daemon`: run a ghoist per app listed in a JSON config, reloaded live.
- Run a prebuilt binary, or any command via `sh -c`, in place of building.
- Daemon: back off restarts of apps that keep dying.
- `-prefix` tags terminal lines with the app name; the daemon sets it.
- Daemon jobs: entries with `"every": "15m"` run on a schedule.
- `-watch=false -keepalive=false` exits when the app does.
- Daemon jobs: `"cron": "30 3 * * *"` schedules, via robfig/cron.
- `-name` overrides the app name; daemon entries take a `"name"`.
- `-grace` defaults to 30s (was 5s).

## 2026-10-17

- Name binaries after the package dir plus a short hash.

## 2026-10-13

- Log with slog; colour terminal output.
- `-watch` and `-logs` flags.

## 2026-10-12

- Run `go generate` before each build.
- Debounce change-triggered rebuilds.

## 2026-10-07

- Rebuild on change with a cooldown, keep the app alive, graceful shutdown.
- Initial release: build, run and live-reload a Go app.

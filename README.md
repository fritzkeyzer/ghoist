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

If the app exits on its own, it is restarted (`-keepalive`, default on). The delay
doubles from 1s up to 30s while it keeps dying within 30s of starting.

Unix only (macOS, Linux, BSD).

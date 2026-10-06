# ghoist

Live reload for Go apps. Use it in place of `go build`.

```sh
go install github.com/fritzkeyzer/ghoist/cmd/ghoist@latest

ghoist ./cmd/server -- -addr :8080
ghoist -idle 2s -- -tags dev ./cmd/server -- -addr :8080
```

Ghoist builds your app, runs it, and watches the source dirs it depends on.
Once changes settle (`-idle`, default 10s), or every `-poll` (default 2m), it rebuilds.
The app is restarted only when the build succeeds and the binary changed:
SIGTERM first, then SIGKILL after `-grace` (default 5s).

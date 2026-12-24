# ownserve

Deploy to hardware you already own. North star: the developer experience of the best hosted platforms — one command, zero config, immutable deploys — with nothing hosted by ownserve.

## Commands
- Build: `./build.sh` (the binary for this machine plus `ownserve-linux-amd64|arm64`, which `ownserve relay setup` installs on the server)
- Test: `go test ./...`
- Try it: `./ownserve deploy <dir>`, `./ownserve ls`, `./ownserve logs <app> -f`, `./ownserve rm <app>`, `./ownserve stop`

## Shape
- One Go binary: the CLI, the daemon (`ownserve daemon`) and the relay (`ownserve relay run`). Standard library only, except `golang.org/x/crypto/acme/autocert` for Let's Encrypt.
- Layout: `cmd/ownserve` is the entry point; everything else is under `internal/`:
  - `cli` commands (deploy, ls, logs, rm, autostart, connect, relay setup) · `daemon` app state, deploys, HTTP API on `~/.ownserve/ownserve.sock`, routing for own-domain addresses
  - `detect` framework detection · `runner` tarball upload, static server, process supervisor
  - `tunnel` public URL via cloudflared/tailscale/ngrok (`--via`) · `cloudflare` own domain through Cloudflare (`ownserve connect`) · `relay` own domain through the user's own server: protocol, server and device client
  - `dns` lookups over HTTPS · `paths` where state lives
- The CLI uploads the project as a tarball over HTTP even on the same machine, so a remote device is only a transport change.
- Traffic: tunnel program → stable per-app local port → handler swapped atomically per deploy → static files or the app process on `$PORT`.
- Own domain: one named Cloudflare tunnel per device shared by all apps; `routeHost` in `internal/daemon` picks the app by Host. Each app gets its own DNS record (no wildcard), so several devices can share a domain. Login and config are isolated in `~/.ownserve/cloudflare`.
- Own server (`--via relay`): the VPS reads the hostname on :443 and passes the still-encrypted connection to the device; HTTPS ends in the daemon, which holds the Let's Encrypt certificates (`~/.ownserve/certs`). The VPS keeps only its own key in `/etc/ownserve`. The protocol is described in the `relay` package doc. Nothing is hosted by ownserve itself.
- Testing the relay without a VPS: a systemd+sshd Docker container with ports 80/443 mapped, Pebble as the certificate authority (`OWNSERVE_ACME_URL`, `OWNSERVE_ACME_CA`), and `*.localtest.me` names, which resolve to 127.0.0.1. Use Pebble 2.5.1: newer ones omit a header the acme library needs.
- State lives in `~/.ownserve` (`state.json`, `apps/<name>/deployments/<id>/`, `apps/<name>/log`).

## Rules
- Unix only for now (process groups, unix socket). No Windows code paths.
- Stop tunnel programs by process group, never by single pid: `tailscale` can be a wrapper script, and a surviving child keeps the app public.
- Never announce a public URL before its DNS record exists (see `publish` in `internal/tunnel`).
- DNS checks go through `dns.Lookup` (Cloudflare's resolver, then Google's): some networks block 1.1.1.1.
- No ownserve-run cloud: developers bring their own server, IP and domain.

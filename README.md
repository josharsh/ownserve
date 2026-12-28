# ownserve

Deploy to hardware you already own.

One command builds your project and runs it on your own machine, with a public HTTPS URL.
No hosting account, no containers and no config file.

[![ownserve demo: a terminal showing a deploy going live](video/poster.jpg)](https://youtu.be/wwcxEq46wlk)

▶ [Watch the 46-second demo on YouTube](https://youtu.be/wwcxEq46wlk)

```
$ cd api
$ ownserve deploy --domain api.example.com
Deploying api to macbook
  Detected node
  $ npm install
  $ npm run start

✓ api is live (node, 7s)

  Public  https://api.example.com
  Local   http://localhost:56135
```

> **Status: early.** ownserve works day to day on macOS, but it is young software.
> Read [Status and limits](#status-and-limits) before you rely on it.

## What it does

- **Zero config.** Detects Next.js, Vite, Astro, Create React App, plain Node servers and static sites, then installs, builds and runs them. npm, pnpm, yarn and bun are picked from the lockfile.
- **Safe deploys.** A new version starts next to the live one and traffic switches only once it is up. A failed build never replaces a working site.
- **Stays up.** Crashed apps restart, the Mac is kept awake while it hosts something, and `ownserve autostart on` brings everything back at login.
- **Public HTTPS.** Through your own domain and server, or through a free tunnel when you just want a link.
- **Nothing in between.** There is no ownserve cloud. You bring the machine, and optionally the domain and a small server.

## Install

You need Go 1.21 or newer. On a recent macOS use a current Go release: programs built
with Go 1.21 may not start there.

```sh
git clone https://github.com/josharsh/ownserve
cd ownserve
./build.sh
sudo ln -s "$PWD/ownserve" /usr/local/bin/ownserve
```

`build.sh` also produces the Linux builds that `ownserve relay setup` installs on a server.

## Quick start

```sh
cd my-project
ownserve deploy
```

Without options the app gets a free, random `trycloudflare.com` address, which needs
[`cloudflared`](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/)
(`brew install cloudflared`). That is fine for a demo; for anything you want to keep, use
your own domain.

## Your own domain

Home connections rarely have an address the internet can reach, so something public has to
receive your visitors. With ownserve that is a small Linux server you rent yourself. It only
passes traffic on; your apps and your data stay on your machine.

```sh
ownserve relay setup root@203.0.113.7         # once per server
ownserve deploy --domain app.example.com      # per app
```

Then, where you bought the domain, point the address at the server:

```
A   app   →   203.0.113.7
```

Add `A  *  →  203.0.113.7` instead and every later app needs no DNS change.

### How it works

```
visitor ──HTTPS──▶ your server :443 ──▶ your machine ──▶ your app
                   reads the hostname,   HTTPS ends here,
                   cannot decrypt        certificates live here
```

- Your machine dials out to the server and keeps that connection open, so it works behind home routers and carrier-grade NAT. Nothing is opened on your router.
- The server reads only the hostname of each incoming connection and forwards the encrypted bytes. It holds no certificates and no app data, so it can be replaced in a minute.
- Certificates come from [Let's Encrypt](https://letsencrypt.org) and are issued to, stored on and renewed by your machine.
- A device needs the relay's key to attach to it. The server listens on ports 80 (redirect to HTTPS) and 443 only.

The server needs a public IPv4 address, systemd, root access (or sudo without a password) over
SSH, and ports 80 and 443 free and open. The smallest VPS on offer is enough.

## Other ways to go public

Chosen with `--via` and remembered per app.

| `--via` | Address | Needs | Good to know |
|---|---|---|---|
| `relay` | `app.yourdomain.com` | Your own Linux server | Described above |
| `cloudflare` | Random `trycloudflare.com` | `cloudflared` | Changes on every restart; can take minutes to appear |
| `tailscale` | Stable name on your tailnet's domain | Tailscale with Funnel enabled | At most three apps per device |
| `ngrok` | Random ngrok address | `ngrok` 3.31 or newer and an account | Changes on every restart |
| `domain` | `app.yourdomain.com` | `cloudflared`; the domain's DNS hosted at Cloudflare | Set up with `ownserve connect yourdomain.com` |

## Commands

```
ownserve [deploy] [dir] [--name app]   build and run a project, with a public HTTPS URL
    --domain app.yourdomain.com        the address to use, on your own domain
    --via relay|domain|cloudflare|tailscale|ngrok
ownserve relay setup root@server-ip    use your own domain through your own server
ownserve relay rm                      uninstall the relay from the server
ownserve connect yourdomain.com        use your own domain through Cloudflare instead
ownserve disconnect                    stop using Cloudflare for that domain
ownserve ls                            list deployed apps
ownserve logs <app> [-f]               show build and runtime logs
ownserve rm <app>                      stop an app and delete it
ownserve stop                          stop the daemon and every app
ownserve autostart on|off              start ownserve and your apps at login
```

Server apps must listen on the port given in `$PORT`.

## Status and limits

- **macOS only as a host.** Developed and tested on Apple Silicon. The code is Unix-only and builds on Linux, but hosting on Linux is untested and `autostart` is macOS-only. There is no Windows support.
- **The relay is new.** It passes end to end against a containerised server and Let's Encrypt's test authority. It has not yet been run on a rented server with production Let's Encrypt.
- **The `domain` route is the least tested.** It has not been run against a live Cloudflare account.
- **No isolation.** Apps run as your user, with your permissions. Deploy only code you trust.
- **Not there yet:** rollback, environment variable management, deploying to another device, and prebuilt releases.
- **Relay details:** IPv4 only, and every device on one relay shares one key.

## Development

```sh
go test ./...
./build.sh
```

```
cmd/ownserve/          entry point
internal/
  cli/                 the commands
  daemon/              app state, deploys, routing; the long-running process
  detect/              works out how to build and run a project
  runner/              upload, static file server, process supervisor
  tunnel/              public URLs through cloudflared, Tailscale and ngrok
  relay/               your own server: protocol, server side, device side
  cloudflare/          your own domain through a Cloudflare tunnel
  dns/                 lookups over HTTPS
  paths/               where state lives on disk
```

The design and the rules the code follows are summarised in [CLAUDE.md](CLAUDE.md).
See [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request, and
[SECURITY.md](SECURITY.md) to report a vulnerability.

## License

[MIT](LICENSE)

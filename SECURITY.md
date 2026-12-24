# Security

## Reporting a vulnerability

Please do not open a public issue. Report it privately through the repository's
**Security** tab, with **Report a vulnerability**. Include what you found, how to reproduce
it, and what an attacker could do with it.

You should get a reply within a week. Once a fix is released, you will be credited unless
you prefer otherwise.

Only the latest version is supported.

## What ownserve does and does not protect

- **Apps are not isolated.** A deployed app runs as your user and can read whatever you can. Deploy only code you trust.
- **The relay cannot read traffic.** It forwards encrypted connections by hostname. HTTPS ends on your machine, which also holds the certificates and their keys in `~/.ownserve/certs`.
- **The relay key is a shared secret.** Any device holding it can serve addresses through that relay. It is stored in `~/.ownserve/relay.json` on each device and in `/etc/ownserve` on the server.
- **The daemon listens on a Unix socket** at `~/.ownserve/ownserve.sock`, readable and writable by your user only.

# Contributing

Thanks for your interest in ownserve. It is a small project with a narrow goal: one command
that puts a project online from hardware its owner already has.

## Before you write code

Open an issue first for anything larger than a bug fix, so we can agree on the approach.
Changes that fit the project well:

- Keep it one binary. The Go standard library is the default; a new dependency needs a strong reason.
- Keep it zero config. Prefer detecting something over adding a flag.
- No hosted service. ownserve must keep working with only what the user owns.

## Working on it

You need Go 1.21 or newer.

```sh
go test ./...     # run the tests
./build.sh        # build ownserve and the Linux relay builds
./ownserve deploy path/to/a/project
```

`CLAUDE.md` summarises how the pieces fit together and the rules the code follows.

To exercise the relay without renting a server, run a systemd container with sshd and ports
80 and 443 mapped, use [Pebble](https://github.com/letsencrypt/pebble) 2.5.1 as the
certificate authority (`OWNSERVE_ACME_URL`, `OWNSERVE_ACME_CA`), and deploy to a
`*.localtest.me` name, which resolves to 127.0.0.1.

## Pull requests

- Run `gofmt`, `go vet ./...` and `go test ./...`. CI runs the same checks.
- Add a test when you change logic that can be tested without the network.
- Say in the description what you ran by hand, since much of ownserve only shows its bugs in a real deploy.
- Keep each pull request to one change.

## Reporting bugs

Include the command you ran, what you expected, what happened, your OS, and the relevant
lines of `ownserve logs <app>` or `~/.ownserve/daemon.log`. Remove anything private first.

Security problems go through [SECURITY.md](SECURITY.md), not public issues.

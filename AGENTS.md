This is a contract, not a suggestion.

This file holds what agents need to know of chess alone. The rules every
lixenwraith repository shares are in [AGENTS-COMMON.md](AGENTS-COMMON.md), and
they bind every repository in the task: read them before this file. Line 1 of each
copy is its version; `head -n1 ../*/AGENTS-COMMON.md` lists the copies in the
task's checkouts, and where another lixenwraith repository's copy is higher than
this one's, read that copy first. Where this file and AGENTS-COMMON.md disagree,
this file holds for chess.

# chess

A Go server providing a RESTful API for chess gameplay with user authentication.
Its own rules core validates every move; Stockfish plays the computer opponents.
[doc/architecture.md](doc/architecture.md) says how it works, and
[doc/todo.md](doc/todo.md) what is owed.

## Scope

- A change `lixenwraith/auth` needs lands in that module, under its own rules, and
  chess takes its tag.

## Gates

`go build ./...`, `go vet ./...`, `gofmt -l` on changed files and `go test` on the
packages the change touches. The database tests skip unless `CHESS_TEST_DSN` names
a disposable PostgreSQL 18 database, and the rules-core cross-check needs Stockfish
in `PATH`.
- A change to platform-sensitive code also cross-builds, cgo off:
  `GOOS=freebsd GOARCH=amd64 go build ./cmd/chess-server` and
  `GOOS=js GOARCH=wasm go build ./cmd/chess-client-cli`.
- A change to the web client runs its Playwright suite (`make test-e2e`, against a
  server started with `WEB_PORT=9090 test/run-test-server.sh`).
- A change to code a fuzz target reads runs that target a minute
  (`go test -run '^$' -fuzz '^FuzzParsePGN$' -fuzztime=1m <package>`).
- CI runs the `-race` tests, with the cross builds and the web client's suite.

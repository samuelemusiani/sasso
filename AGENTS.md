# AGENTS.md

Developer documentation is in [docs](docs/).

- Database changes must follow [docs/database.md](docs/database.md).
- When you change the Prometheus metrics (add, remove or rename one, or change
  its labels), update the Grafana dashboard
  [docs/grafana-dashboard.json](docs/grafana-dashboard.json) in the same commit.

## Architecture

- The server is the only component that keeps state. The router and the VPN
  are stateless reconcilers that apply the server's state every cycle: put
  decisions on the server.

## Code style

- Keep comments to a bare minimum: add one only where the code is really not
  clear without it, or on an exported identifier that needs a short
  explanation.
- Before writing a helper, search for a function that already does the job
  (e.g. in `server/db` or `server/proxmox/utils.go`). Don't add duplicates or
  thin wrappers, and write short logic inline when it's used in only a few
  places.
- Don't add code paths for old data: assume stored data is valid once the
  migrations and upgrade steps have run.
- Don't write unit tests unless asked, and don't reshape code only to make it
  testable (single-implementation interfaces, split-out helpers, parameters in
  place of package globals).

## Checks

Before committing, run `go build ./...`, `go vet ./...`,
`golangci-lint run ./...` and `just check-format`, plus `npm run type-check` in
`frontend/` if the frontend changed.

- `go tool deadcode ./server ./router ./vpn` must print nothing: remove the
  code your change left unused.
- `go build` needs `server/_front` to exist: run `just build` first, or create
  an empty file in it as CI does.
- Never run `npm run lint` or `npm run format`: they rewrite every file. Check
  the files you changed with `npx eslint <files>` and
  `npx prettier --check <files>` from `frontend/`.

## Commits

- One line in Conventional Commits style, e.g. `fix(server): ...`, naming
  exactly what changed (function, handler or area). No body.
- Never stage files: staging marks what the owner has reviewed. Stop with your
  changes unstaged and propose the commit message. A commit includes only what
  the owner staged.

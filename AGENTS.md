# AGENTS.md

Developer documentation is in [docs](docs/).

- Database changes must follow [docs/database.md](docs/database.md).
- When you change the Prometheus metrics (add, remove or rename one, or change
  its labels), update the Grafana dashboard
  [docs/grafana-dashboard.json](docs/grafana-dashboard.json) in the same commit.

## Code style

- Keep comments to a bare minimum: add one only where the code is really not
  clear without it, or on an exported identifier that needs a short
  explanation.

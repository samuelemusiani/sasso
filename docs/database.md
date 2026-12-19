# Database migrations

The server schema is managed with [goose](https://github.com/pressly/goose).
The migrations in `server/db/migrations` are embedded in the server binary and
applied at start. Applied versions are recorded in `goose_db_version`.

For new migrations:

- Name them `0000N_name.sql`, numbered sequentially. Never edit a migration
  that has been released: add a new one.
- Schema changes are written in SQL.
- Go migrations only for data changes that need logic. They use raw SQL on the
  migration's transaction, never the gorm models, which describe the current
  schema and not the one at that point of the history.
- Migrations are forward-only: there is no `-- +goose Down`. To roll back,
  restore the database backup taken before the upgrade.
- Each migration runs in one transaction. Use `-- +goose NO TRANSACTION` only
  for statements that cannot run in one, such as `CREATE INDEX CONCURRENTLY`.
- The gorm models in `server/db` must match the schema the migrations produce.
  Nothing checks this automatically: change both in the same commit.

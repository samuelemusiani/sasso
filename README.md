# Sasso

Sasso is a VPS built on top of Proxmox. It allows users to create and manage
virtual machines in a controlled and secure environment, without giving them
direct access to the Proxmox cluster.

This service should be used when multiple users need to create and manage their
own virtual machines, but they don't have direct access to the Proxmox cluster
where the VMs are hosted.

Sasso provides resource management for each user through a web interface.
It creates every virtual machine in a separate Proxmox VNet using a VXLAN Zone
to keep the VMs from differente users isolated from each other.

> [!WARNING]
> At the moment Sasso is in an early stage of development. Expect bugs, missing
> features and breaking changes.

This service was developed to be used by [ADMStaff](https://students.cs.unibo.it).

Please refer to the [Wiki](https://github.com/samuelemusiani/sasso/wiki) for more
information about the architecture, how to deploy and how to use Sasso.

## Database migrations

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

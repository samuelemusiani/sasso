# Proxmox permissions

Run Sasso with its own Proxmox user, limited to one pool and one SDN zone.

## Setup

Run as root on a Proxmox node, with the values of your `config.toml`:

```sh
POOL=sasso            # proxmox.clone.pool
ZONE=sasso            # proxmox.network.sdn_zone, must exist
TEMPLATES="900900000" # proxmox.templates
STORAGES="local"      # storage of the VM disks and proxmox.backup.storage
OTHER_VNETS=""        # VNets in the zone that Sasso didn't create

pveum role add SassoVM --privs "VM.Allocate,VM.Audit,VM.Backup,VM.PowerMgmt,VM.Config.CPU,VM.Config.Memory,VM.Config.Disk,VM.Config.Network,VM.Config.Cloudinit,VM.Config.Options"
pveum role add SassoAudit --privs "Sys.Audit,VM.Audit"
pveum role add SassoSDN --privs "SDN.Allocate,SDN.Use"
pveum role add SassoSDNApply --privs "SDN.Allocate"

pveum pool add "$POOL"
pveum user add sasso@pve

acl() { pveum acl modify "$1" --users sasso@pve --roles "$2" --propagate "$3"; }

acl "/pool/$POOL" SassoVM 1
acl /vms SassoAudit 1
acl /nodes SassoAudit 1
acl /sdn SassoSDNApply 0
acl "/sdn/zones/$ZONE" SassoSDN 1
for t in $TEMPLATES; do acl "/vms/$t" PVETemplateUser 0; done
for s in $STORAGES; do acl "/storage/$s" PVEDatastoreUser 1; done
for v in $OTHER_VNETS; do acl "/sdn/zones/$ZONE/$v" NoAccess 1; done

pveum user token add sasso@pve server --privsep 0
```

The last command prints the secret only once. In `config.toml`:

```toml
[proxmox]
token_id = "sasso@pve!server"
secret = "<secret>"

[proxmox.clone]
pool = "sasso"
```

## Explanation of the permissions

| Path | Role | Needed to |
| --- | --- | --- |
| `/pool/<pool>` | `SassoVM` | create, configure, start, back up, restore and delete the VMs of the pool |
| `/vms` | `SassoAudit` | see which VM IDs and VNets are used by VMs outside the pool |
| `/nodes` | `SassoAudit` | read the status of the nodes |
| `/vms/<template>` | `PVETemplateUser` | clone the template |
| `/storage/<storage>` | `PVEDatastoreUser` | allocate disks and backups |
| `/sdn` | `SassoSDNApply` | apply the SDN changes |
| `/sdn/zones/<zone>` | `SassoSDN` | create and delete VNets, attach VMs to them |
| `/sdn/zones/<zone>/<vnet>` | `NoAccess` | keep Sasso away from a VNet it didn't create |

- `/sdn` must not propagate, or Sasso could change every zone.
- A permission on a deeper path replaces the inherited one. This is why
  `NoAccess` works, and why the role on a template must include `VM.Audit`.

## When something changes

- New template or storage: add its permission.
- New VNet in the zone, not created by Sasso: add `NoAccess` for it.
- VMs that Sasso created without a pool: add them with
  `pveum pool modify <pool> --vms <id>,<id>`, or Sasso can only read them. The
  command changes nothing if one of the VMs is already in a pool.

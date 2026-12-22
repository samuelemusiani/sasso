package proxmox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	gprox "github.com/luthermonson/go-proxmox"
	"samuelemusiani/sasso/server/db"
)

var (
	errRetry        = errors.New("retry")
	errLeavePending = errors.New("leave pending")
)

// processBackupRequests runs fn on every pending request of type reqType
// whose VM is on the cluster. fn's error decides the request status: nil
// completes it, errRetry counts an attempt, errLeavePending leaves it pending
// and any other error fails it.
func processBackupRequests(parentCtx context.Context, vmNodes map[uint64]string, reqType string, fn func(ctx context.Context, r *db.BackupRequest, node *gprox.Node) error) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Processing backup requests in worker", "type", reqType)

	bkr, err := db.GetBackupRequestWithStatusAndType(BackupRequestStatusPending, reqType)
	if err != nil {
		logger.Error("failed to get backup requests", "status", BackupRequestStatusPending, "type", reqType, "error", err)

		return
	}

	for i := range bkr {
		if parentCtx.Err() != nil {
			return
		}

		r := &bkr[i]

		if time.Since(r.CreatedAt) > backupRequestMaxAge {
			logger.Error("Backup request is too old", "id", r.ID, "type", reqType, "vmid", r.VMID, "created_at", r.CreatedAt)
			setDBBackupRequestStatus(r.ID, BackupRequestStatusFailed)

			continue
		}

		logger.Debug("Processing backup request", "id", r.ID, "type", reqType)

		nodeName, ok := vmNodes[uint64(r.VMID)]
		if !ok {
			logger.Error("Backup request VM not found on cluster resources", "id", r.ID, "type", reqType, "vmid", r.VMID)
			setDBBackupRequestStatus(r.ID, BackupRequestStatusFailed)

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			logger.Error("failed to get Proxmox node", "node", nodeName, "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		err = fn(parentCtx, r, node)

		switch {
		case err == nil:
			setDBBackupRequestStatus(r.ID, BackupRequestStatusCompleted)
		case errors.Is(err, errRetry):
			logger.Error("Backup request attempt failed", "id", r.ID, "type", reqType, "vmid", r.VMID, "error", err)
			countBackupRequestAttempt(r.ID)
		case errors.Is(err, errLeavePending):
			logger.Warn("Leaving backup request pending", "id", r.ID, "type", reqType, "vmid", r.VMID, "error", err)
		default:
			logger.Error("Backup request failed", "id", r.ID, "type", reqType, "vmid", r.VMID, "error", err)
			setDBBackupRequestStatus(r.ID, BackupRequestStatusFailed)
		}
	}
}

func setDBBackupRequestStatus(id uint, status string) {
	err := db.UpdateBackupRequestStatus(id, status)
	if err != nil {
		logger.Error("failed to update backup request status", "status", status, "id", id, "error", err)
	}
}

func countBackupRequestAttempt(id uint) {
	err := db.CountBackupRequestAttempt(id, backupRequestMaxAttempts)
	if err != nil {
		logger.Error("failed to count backup request attempt", "id", id, "error", err)
	}
}

func applyBackupDelete(parentCtx context.Context, r *db.BackupRequest, node *gprox.Node) error {
	if r.Volid == nil {
		return errors.New("volid is nil")
	}

	storage := node.StorageRef(cBackup.Storage)

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	t, err := storage.DeleteContent(ctx, *r.Volid)

	cancel()

	if err != nil {
		// The request fails only if the backup is known to be gone,
		// otherwise the error is considered transient.
		backups, lerr := getProxmoxStorageBackups(parentCtx, storage, r.VMID)
		if lerr == nil && !slices.ContainsFunc(backups, func(b *gprox.StorageContent) bool { return b.Volid == *r.Volid }) {
			return fmt.Errorf("volid %s not found on storage: %w", *r.Volid, err)
		}

		return fmt.Errorf("%w: failed to delete content: %w", errRetry, err)
	}

	err = waitForProxmoxTaskCompletion(parentCtx, t)
	if err != nil {
		return fmt.Errorf("failed to delete backup: %w", err)
	}

	return nil
}

func applyBackupRestore(parentCtx context.Context, r *db.BackupRequest, node *gprox.Node) error {
	v, bkConfig, err := validateRestore(parentCtx, r, node)
	if err != nil {
		return err
	}

	// The restore replaces the whole VM configuration with the one in the
	// backup. Cores and RAM are forced to the values in the DB, which is
	// authoritative for the resource limits, and the description to the
	// marker, which older backups may lack.
	options := []gprox.VirtualMachineOption{
		{Name: "force", Value: "1"},
		{Name: "archive", Value: r.Volid},
		{Name: "cores", Value: v.Cores},
		{Name: "memory", Value: v.RAM},
		{Name: "description", Value: vmMarker(v)},
	}

	ifaces, err := db.GetInterfacesByVMID(v.ID)
	if err != nil {
		return fmt.Errorf("%w: failed to get interfaces of VM %d: %w", errRetry, v.ID, err)
	}

	netNames, err := interfaceNetNames(ifaces)
	if err != nil {
		return fmt.Errorf("%w: %w", errRetry, err)
	}

	// Proxmox refuses the restore if the token can't use the bridge of a card,
	// which includes any deleted VNet. The cards on a VNet the VM no longer
	// uses are restored without bridge and reconcileRestoredNets removes them.
	usableNets := slices.Collect(maps.Values(netNames))

	for key, value := range bkConfig {
		if !strings.HasPrefix(key, "net") {
			continue
		}

		usable := slices.ContainsFunc(strings.Split(value, ","), func(part string) bool {
			bridge, found := strings.CutPrefix(part, "bridge=")

			return found && slices.Contains(usableNets, bridge)
		})
		if !usable {
			options = append(options, gprox.VirtualMachineOption{Name: key, Value: "virtio"})
		}
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	t, err := node.NewVirtualMachine(ctx, int(r.VMID), options...)

	cancel()

	if err != nil {
		return fmt.Errorf("%w: failed to create new vm: %w", errRetry, err)
	}

	err = waitForProxmoxTaskCompletion(parentCtx, t)
	if err != nil && !errors.Is(err, ErrTaskFailed) && parentCtx.Err() != nil {
		// The server is shutting down. The request stays pending, so the
		// restore is performed again at the next start.
		return fmt.Errorf("%w: restore interrupted by shutdown: %w", errLeavePending, err)
	}

	if err != nil {
		rerr := reconcileVMAfterRestore(parentCtx, node, uint64(r.VMID), restoreFailed)
		if errors.Is(rerr, errRestoredNetsNotReconciled) {
			return fmt.Errorf("%w: restore failed (%w), then %w", errLeavePending, err, rerr)
		}

		if rerr != nil {
			logger.Error("failed to reconcile VM after failed restore", "id", r.ID, "vmid", r.VMID, "error", rerr)
		}

		return fmt.Errorf("failed to restore backup: %w", err)
	}

	// The reconciliation must happen before the request is marked as
	// completed: a VM with a pending restore request can't be started.
	err = reconcileVMAfterRestore(parentCtx, node, uint64(r.VMID), restoreSucceeded)
	if errors.Is(err, errRestoredNetsNotReconciled) {
		return fmt.Errorf("%w: %w", errLeavePending, err)
	}

	if err != nil {
		logger.Error("failed to reconcile VM after restore, setting it to pre-configuring", "id", r.ID, "vmid", r.VMID, "error", err)

		setDBVMStatus(uint64(r.VMID), VMStatusPreConfiguring)
	}

	return nil
}

// validateRestore returns the VM to restore and the VM config in the backup.
// Every error but a DB failure fails the request instead of leaving it
// pending, as a pending restore blocks start and stop of the VM.
func validateRestore(parentCtx context.Context, r *db.BackupRequest, node *gprox.Node) (*db.VM, map[string]string, error) {
	if r.Volid == nil {
		return nil, nil, errors.New("volid is nil")
	}

	v, err := db.GetVMByID(uint64(r.VMID))
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil, errors.New("VM not found in DB")
	}

	if err != nil {
		return nil, nil, fmt.Errorf("%w: failed to get VM from DB: %w", errRetry, err)
	}

	if v.Status != string(VMStatusStopped) || v.CreatedAt.After(r.CreatedAt) {
		return nil, nil, fmt.Errorf("VM is %s or was created after the request", v.Status)
	}

	// The restore recreates the disk at the size it had at backup time.
	// This is the authoritative check: another restore of the same VM may
	// have lowered the disk in the DB after the request was accepted.
	bkConfig, err := getProxmoxBackupConfig(parentCtx, node, *r.Volid)
	if err != nil {
		return nil, nil, fmt.Errorf("backup disk size unknown: %w", err)
	}

	bkDisk, err := getSizeFromStorageString(bkConfig["scsi0"])
	if err != nil {
		return nil, nil, fmt.Errorf("backup disk size unknown: %w", err)
	}

	if bkDisk > v.Disk {
		return nil, nil, fmt.Errorf("backup disk (%d) is larger than VM disk (%d)", bkDisk, v.Disk)
	}

	return v, bkConfig, nil
}

// restoreOutcome tells reconcileVMAfterRestore whether the Proxmox restore
// task succeeded.
type restoreOutcome int

const (
	restoreSucceeded restoreOutcome = iota
	restoreFailed
)

var errRestoredNetsNotReconciled = errors.New("network cards not reconciled after restore")

// reconcileVMAfterRestore aligns the DB row and the Proxmox VM after a restore
// (successful or not). Cores and RAM in the DB are authoritative: if the VM in
// Proxmox does not match, the VM is set to 'pre-configuring' so that
// configureVMs applies the DB values. The disk is handled by
// reconcileRestoredDisk.
func reconcileVMAfterRestore(parentCtx context.Context, node *gprox.Node, vmID uint64, outcome restoreOutcome) error {
	// The restore replaced the SSH keys with those in the backup
	err := db.UpdateVMSSHKeysApplied(vmID, nil)
	if err != nil {
		return err
	}

	vm, err := getProxmoxVM(parentCtx, node, int(vmID))
	if err != nil {
		return err
	}

	v, err := db.GetVMByID(vmID)
	if err != nil {
		return fmt.Errorf("failed to get VM %d from DB: %w", vmID, err)
	}

	err = reconcileRestoredNets(parentCtx, vm, vmID)
	if err != nil {
		return fmt.Errorf("%w: %w", errRestoredNetsNotReconciled, err)
	}

	realCores := 0
	if vm.VirtualMachineConfig.Cores != nil {
		realCores = *vm.VirtualMachineConfig.Cores
	}

	realRAM := uint(vm.VirtualMachineConfig.Memory)

	// Proxmox upgrades the packages if ciupgrade is not set
	ciUpgrade := vm.VirtualMachineConfig.CIUpgrade
	realUpgrade := ciUpgrade == nil || bool(*ciUpgrade)

	succeeded := outcome == restoreSucceeded
	exceeds := realCores > int(v.Cores) || realRAM > v.RAM
	differs := realCores != int(v.Cores) || realRAM != v.RAM || realUpgrade != v.UpgradePackages ||
		(cClone.UserVMNames && vm.VirtualMachineConfig.Name != v.Name)

	// After a failed restore the VM may have no disk: configureVMs can't
	// complete such a VM, so it is set to 'pre-configuring' only when it has
	// more resources than allowed.
	if exceeds || (succeeded && differs) {
		logger.Warn("VM config differs from DB after restore", "vmid", vmID, "cores", realCores, "db_cores", v.Cores, "ram", realRAM, "db_ram", v.RAM,
			"name", vm.VirtualMachineConfig.Name, "db_name", v.Name, "upgrade_packages", realUpgrade, "db_upgrade_packages", v.UpgradePackages, "restore_succeeded", succeeded)

		err = db.UpdateVMStatus(vmID, string(VMStatusPreConfiguring))
		if err != nil {
			return fmt.Errorf("failed to set VM %d to pre-configuring: %w", vmID, err)
		}
	}

	return reconcileRestoredDisk(vm, v, outcome)
}

// interfaceNetNames maps the IDs of the VNets used by ifaces to their names.
func interfaceNetNames(ifaces []db.Interface) (map[uint]string, error) {
	netNames := make(map[uint]string)

	for _, iface := range ifaces {
		if _, ok := netNames[iface.VNetID]; ok {
			continue
		}

		n, err := db.GetNetByID(iface.VNetID)
		if err != nil {
			return nil, fmt.Errorf("failed to get net %d: %w", iface.VNetID, err)
		}

		netNames[iface.VNetID] = n.Name
	}

	return netNames, nil
}

// reconcileRestoredNets keeps only the cards that match a ready interface row
func reconcileRestoredNets(parentCtx context.Context, vm *gprox.VirtualMachine, vmID uint64) error {
	ifaces, err := db.GetInterfacesByVMID(vmID)
	if err != nil {
		return fmt.Errorf("failed to get interfaces of VM %d: %w", vmID, err)
	}

	netNames, err := interfaceNetNames(ifaces)
	if err != nil {
		return err
	}

	keptCards := make(map[string]bool)
	keptIfaces := make(map[uint]bool)

	for key, value := range vm.VirtualMachineConfig.Nets {
		bridge, tag := "", ""

		for part := range strings.SplitSeq(value, ",") {
			if b, found := strings.CutPrefix(part, "bridge="); found {
				bridge = b
			} else if t, found := strings.CutPrefix(part, "tag="); found {
				tag = t
			}
		}

		ipconfig := vm.VirtualMachineConfig.IPConfigs["ipconfig"+strings.TrimPrefix(key, "net")]

		i := slices.IndexFunc(ifaces, func(iface db.Interface) bool {
			wantTag := ""
			if iface.VlanTag != 0 {
				wantTag = strconv.FormatUint(uint64(iface.VlanTag), 10)
			}

			return key == fmt.Sprintf("net%d", iface.LocalID) &&
				iface.Status == string(InterfaceStatusReady) &&
				bridge == netNames[iface.VNetID] &&
				tag == wantTag &&
				ipconfig == ipConfigValue(&iface)
		})
		if i != -1 {
			keptCards[key] = true
			keptIfaces[ifaces[i].ID] = true
		}
	}

	var toDelete []string

	for key := range vm.VirtualMachineConfig.Nets {
		if !keptCards[key] {
			toDelete = append(toDelete, key)
		}
	}

	for key := range vm.VirtualMachineConfig.IPConfigs {
		if !keptCards["net"+strings.TrimPrefix(key, "ipconfig")] {
			toDelete = append(toDelete, key)
		}
	}

	if len(toDelete) > 0 {
		slices.Sort(toDelete)
		logger.Warn("Removing network cards not declared by Sasso after restore", "vmid", vmID, "options", toDelete)

		err := configureVM(parentCtx, vm, gprox.VirtualMachineOption{Name: "delete", Value: strings.Join(toDelete, ",")})
		if err != nil {
			return fmt.Errorf("failed to remove network cards of VM %d: %w", vmID, err)
		}
	}

	for _, iface := range ifaces {
		switch {
		case keptIfaces[iface.ID] || iface.Status == string(InterfaceStatusPreCreating):
		case iface.Status == string(InterfaceStatusPreDeleting) || iface.Status == string(InterfaceStatusDeleting):
			// deleteInterfaces would delete the card now at its stale LocalID
			err = db.DeleteInterfaceByID(iface.ID)
			if err != nil {
				return fmt.Errorf("failed to delete interface %d: %w", iface.ID, err)
			}
		default:
			_, err = db.UpdateInterfaceIfStatus(iface.ID, iface.Status, map[string]any{"status": string(InterfaceStatusPreCreating)})
			if err != nil {
				return fmt.Errorf("failed to set interface %d to pre-creating: %w", iface.ID, err)
			}
		}
	}

	return nil
}

// reconcileRestoredDisk applies the disk policy after a restore: the disk
// stays as restored and the DB is updated to its real size, in both
// directions, so the DB is never smaller than what exists in Proxmox.
func reconcileRestoredDisk(vm *gprox.VirtualMachine, v *db.VM, outcome restoreOutcome) error {
	scsi0, ok := vm.VirtualMachineConfig.SCSIs["scsi0"]
	if !ok {
		if outcome == restoreSucceeded {
			return fmt.Errorf("scsi0 not found on VM %d after restore", v.ID)
		}

		logger.Warn("scsi0 not found on VM after failed restore, leaving DB disk unchanged", "vmid", v.ID)

		return nil
	}

	size, err := getSizeFromStorageString(scsi0)
	if err != nil {
		return fmt.Errorf("failed to parse scsi0 of VM %d (%q): %w", v.ID, scsi0, err)
	}

	if size == v.Disk {
		return nil
	}

	// Should not happen: restores of backups with a disk larger than the VM
	// disk are refused. Kept as a safety net.
	if size > v.Disk {
		logger.Warn("Restored disk is larger than DB value, updating DB", "vmid", v.ID, "disk", size, "db_disk", v.Disk)
	} else {
		logger.Debug("Restored disk differs from DB value, updating DB", "vmid", v.ID, "disk", size, "db_disk", v.Disk)
	}

	err = db.UpdateVMDisk(v.ID, size)
	if err != nil {
		return fmt.Errorf("failed to update disk of VM %d: %w", v.ID, err)
	}

	return nil
}

func applyBackupCreate(parentCtx context.Context, r *db.BackupRequest, node *gprox.Node) error {
	notes, err := generateBackNotes(r.Name, r.Notes, r.OwnerID, r.OwnerType)
	if err != nil {
		return fmt.Errorf("failed to generate backup notes: %w", err)
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	t, err := node.Vzdump(ctx, &gprox.VirtualMachineBackupOptions{
		Storage:       cBackup.Storage,
		VMID:          uint64(r.VMID),
		Mode:          "snapshot",
		Remove:        new(gprox.IntOrBool(false)),
		Compress:      "zstd",
		NotesTemplate: notes,
	})

	cancel()

	if err != nil {
		return fmt.Errorf("%w: failed to create vzdump: %w", errRetry, err)
	}

	err = waitForProxmoxTaskCompletion(parentCtx, t)
	if err != nil {
		return fmt.Errorf("failed to create backup: %w", err)
	}

	return nil
}

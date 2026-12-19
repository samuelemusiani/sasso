package proxmox

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	gprox "github.com/luthermonson/go-proxmox"
	"samuelemusiani/sasso/server/db"
	"samuelemusiani/sasso/server/notify"
)

type stringTime struct {
	Value string
	Time  time.Time
}

var (
	vmStatusTimeMap        = make(map[uint64]stringTime)
	vmLastTimePrelaunchMap = make(map[uint64]time.Time)

	// Failed clone tasks per VM. After maxCloneAttempts the VM is set to
	// unknown instead of being cloned again.
	vmCloneFailures = make(map[uint64]int)

	// ID of the VM whose SSH keys configureSSHKeys checked last in Proxmox
	sshKeysCheckCursor uint64
)

const (
	maxCloneAttempts = 3

	// VMs whose SSH keys configureSSHKeys checks in Proxmox every cycle even
	// if they did not change in the DB, to undo changes made outside Sasso
	sshKeysChecksPerCycle = 2
)

func vmMarker(v *db.VM) string {
	return fmt.Sprintf("sasso-%d-%d", v.ID, v.CreatedAt.UnixMicro())
}

func vmHasMarker(parentCtx context.Context, nodeName string, v *db.VM) (bool, error) {
	node, err := getProxmoxNode(parentCtx, client, nodeName)
	if err != nil {
		return false, err
	}

	vm, err := getProxmoxVM(parentCtx, node, int(v.ID))
	if err != nil {
		return false, err
	}

	return strings.TrimSpace(vm.VirtualMachineConfig.Description) == vmMarker(v), nil
}

func setDBVMStatus(id uint64, s VMStatus) {
	err := db.UpdateVMStatus(id, string(s))
	if err != nil {
		logger.Error("failed to update status of VM", "vmid", id, "new_status", s, "err", err)
	}
}

// notifyVMOwner sends a notification about v to the user that owns it, or to
// every member of the group that owns it.
func notifyVMOwner(v *db.VM, toUser, toGroup func(ownerID uint, vmName string) error) error {
	if v.OwnerType == "Group" {
		return toGroup(v.OwnerID, v.Name)
	}

	return toUser(v.OwnerID, v.Name)
}

func notifyVMStatusUpdate(v *db.VM, status string) {
	err := notifyVMOwner(v,
		func(id uint, name string) error {
			return notify.SendVMStatusUpdateNotification(id, name, status)
		},
		func(id uint, name string) error {
			return notify.SendVMStatusUpdateNotificationToGroup(id, name, status)
		})
	if err != nil {
		logger.Error("failed to send VM status update notification", "vmid", v.ID, "new_status", status, "err", err)
	}
}

// resolveVM gets VM id from the Proxmox node that vmNodes maps it to.
func resolveVM(parentCtx context.Context, vmNodes map[uint64]string, id uint64) (*gprox.VirtualMachine, error) {
	nodeName, ok := vmNodes[id]
	if !ok {
		return nil, fmt.Errorf("VM %d not found on cluster resources", id)
	}

	node, err := getProxmoxNode(parentCtx, client, nodeName)
	if err != nil {
		return nil, err
	}

	return getProxmoxVM(parentCtx, node, int(id))
}

// createVMs creates VMs from proxmox that are in the 'pre-creating' status.
func createVMs(parentCtx context.Context, cluster *gprox.Cluster) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Creating VMs in worker")

	vms, err := db.GetVMsWithStatus(string(VMStatusPreCreating))
	if err != nil {
		logger.Error("failed to get VMs with 'creating' status", "error", err)

		return
	}

	if len(vms) == 0 {
		return
	}

	resources, err := getProxmoxResources(parentCtx, cluster, "vm")
	if err != nil {
		logger.Error("failed to get Proxmox resources", "error", err)

		return
	}

	usedVMIDs := make(map[uint64]struct{}, len(resources))
	for _, r := range resources {
		usedVMIDs[r.VMID] = struct{}{}
	}

	// https://github.com/luthermonson/go-proxmox/issues/102
	var optionFull uint8
	if cClone.Full {
		optionFull = 1
	} else {
		optionFull = 0
	}

	for _, v := range vms {
		// avoid doing any operation if the context is canceled
		if parentCtx.Err() != nil {
			return
		}

		if v.Status != string(VMStatusPreCreating) {
			continue
		}

		if _, ok := usedVMIDs[v.ID]; ok {
			logger.Error("VMID already in use on Proxmox, not cloning. Setting status to unknown", "vmid", v.ID)

			setDBVMStatus(v.ID, VMStatusUnknown)

			continue
		}

		template, ok := VMTemplates[v.Template]
		if !ok {
			logger.Error("template not found for VM", "vmid", v.ID, "template", v.Template)

			continue
		}

		if !template.Ready {
			logger.Error("template is not ready to be cloned", "vmid", v.ID, "template", v.Template)

			continue
		}

		logger.Debug("Cloning VM", "vmid", v.ID)

		var vmName string
		if cClone.UserVMNames {
			vmName = v.Name
		} else {
			s := "sasso-%0" + strconv.Itoa(cClone.VMIDVMDigits) + "d"

			uniqueID, err := getUniqueOwnerIDInVM(uint(v.ID))
			if err != nil {
				logger.Error("failed to get unique owner ID for VM naming", "vmid", v.ID, "err", err)

				continue
			}

			vmName = fmt.Sprintf(s, uniqueID)
		}

		cloningOptions := gprox.VirtualMachineCloneOptions{
			Full:        optionFull,
			Target:      cClone.TargetNode,
			Name:        vmName,
			Description: vmMarker(&v),
		}

		// Create the VM in Proxmox
		// Creation implies cloning a template
		cloningOptions.NewID = int(v.ID)
		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		_, task, err := template.VM.Clone(ctx, &cloningOptions)

		cancel()

		if err != nil {
			logger.Error("failed to clone VM", "vmid", v.ID, "error", err)

			continue
		}

		setDBVMStatus(v.ID, VMStatusCreating)

		err = waitForProxmoxTaskCompletion(parentCtx, task)
		if errors.Is(err, ErrTaskFailed) {
			vmCloneFailures[v.ID]++
			if vmCloneFailures[v.ID] < maxCloneAttempts {
				logger.Warn("failed to clone VM, retrying in the next cycle", "vmid", v.ID, "attempt", vmCloneFailures[v.ID], "err", err)
				setDBVMStatus(v.ID, VMStatusPreCreating)

				continue
			}

			logger.Error("failed to clone VM, setting status to unknown", "vmid", v.ID, "attempts", vmCloneFailures[v.ID], "err", err)
			delete(vmCloneFailures, v.ID)
			setDBVMStatus(v.ID, VMStatusUnknown)

			continue
		}

		if err != nil {
			logger.Error("failed to wait for Proxmox task completion", "err", err, "vmid", v.ID)

			continue
		}

		delete(vmCloneFailures, v.ID)
		setDBVMStatus(v.ID, VMStatusPreConfiguring)
	}
}

// deleteVMs deletes VMs from proxmox that are in the 'pre-deleting' status.
func deleteVMs(parentCtx context.Context, vmsLocation map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Deleting VMs in worker")

	vms, err := db.GetVMsWithStatus(string(VMStatusPreDeleting))
	if err != nil {
		logger.Error("failed to get VMs with 'deleting' status", "error", err)

		return
	}

	for _, v := range vms {
		if parentCtx.Err() != nil {
			return
		}

		logger.Debug("Deleting VM", "vmid", v.ID)

		err := db.DeleteAllInterfacesByVMID(v.ID)
		if err != nil {
			logger.Error("failed to delete interfaces for VM", "vmid", v.ID, "err", err)
		}

		nodeName, ok := vmsLocation[v.ID]

		backupNode := nodeName
		if !ok {
			backupNode = cClone.TargetNode
		}

		err = deleteVMUserBackups(parentCtx, backupNode, &v)
		if err != nil {
			logger.Error("failed to delete user backups of VM, retrying in the next cycle", "vmid", v.ID, "err", err)

			continue
		}

		if !ok {
			logger.Error("Can't delete VM. Not found on cluster resources", "vmid", v.ID)

			// If the VM is not found on Proxmox, we just delete it from the DB
			err = db.DeleteVMByID(v.ID)
			if err != nil {
				logger.Error("failed to delete VM", "vmid", v.ID, "err", err)
			}

			continue
		}

		vm, err := resolveVM(parentCtx, vmsLocation, v.ID)
		if err != nil {
			logger.Error("Can't delete VM", "vmid", v.ID, "err", err)

			continue
		}

		if strings.TrimSpace(vm.VirtualMachineConfig.Description) != vmMarker(&v) {
			logger.Error("VM on Proxmox was not created by sasso for this row, not deleting it. Deleting only from DB", "vmid", v.ID, "node", nodeName)

			err = db.DeleteVMByID(v.ID)
			if err != nil {
				logger.Error("failed to delete VM", "vmid", v.ID, "err", err)
			}

			continue
		}

		if vm.Status == "running" {
			err = runTask(parentCtx, vm.Stop)
			if err != nil {
				logger.Error("Can't stop VM before deletion", "err", err, "vmid", v.ID)

				continue
			}
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		task, err := vm.Delete(ctx)

		cancel()

		if err != nil {
			logger.Error("Can't delete VM", "err", err, "vmid", v.ID)

			continue
		}

		setDBVMStatus(v.ID, VMStatusDeleting)

		err = waitForProxmoxTaskCompletion(parentCtx, task)
		if errors.Is(err, ErrTaskFailed) {
			logger.Error("Can't delete VM", "err", err, "vmid", v.ID)
			setDBVMStatus(v.ID, VMStatusUnknown)

			continue
		}

		if err != nil {
			logger.Error("failed to wait for Proxmox task completion", "err", err, "vmid", v.ID)

			continue
		}

		err = db.DeleteVMByID(v.ID)
		if err != nil {
			logger.Error("failed to delete VM", "vmid", v.ID, "err", err)
		}
	}
}

// deleteVMUserBackups deletes the backups the owner made of this VM through
// Sasso: Sasso notes with the VM's owner, taken after the VM was created.
// The storage is shared, so nothing else is touched.
func deleteVMUserBackups(parentCtx context.Context, nodeName string, v *db.VM) error {
	node, err := getProxmoxNode(parentCtx, client, nodeName)
	if err != nil {
		return err
	}

	storage, err := getProxmoxStorage(parentCtx, node, cBackup.Storage)
	if err != nil {
		return err
	}

	backups, err := getProxmoxStorageBackups(parentCtx, storage, uint(v.ID))
	if err != nil {
		return err
	}

	for _, b := range backups {
		bkn, err := parseBackupNotes(b.Notes)
		if err != nil || bkn.SassoVerifier != BackupSassoString || bkn.OwnerType != v.OwnerType || bkn.OwnerID != v.OwnerID ||
			!time.Unix(int64(b.Ctime), 0).After(v.CreatedAt) {
			continue
		}

		if bool(b.Protected) {
			ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
			_, err = storage.ChangeProtection(ctx, false, b.Volid)

			cancel()

			if err != nil {
				return fmt.Errorf("failed to unprotect backup %s: %w", b.Volid, err)
			}
		}

		err = runTask(parentCtx, func(ctx context.Context) (*gprox.Task, error) {
			return storage.DeleteContent(ctx, b.Volid)
		})
		if err != nil {
			return fmt.Errorf("failed to delete backup %s: %w", b.Volid, err)
		}

		logger.Info("Deleted backup of deleted VM", "vmid", v.ID, "volid", b.Volid)
	}

	return nil
}

// This function configures VMs that are in the 'pre-configuring' status.
// Configuration includes setting the name, the number of cores, RAM, disk size
// and SSH keys
func configureVMs(parentCtx context.Context, vmNodes map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Configuring VMs in worker")

	vms, err := db.GetVMsWithStatus(string(VMStatusPreConfiguring))
	if err != nil {
		logger.Error("failed to get VMs with 'pre-configuring' status", "error", err)

		return
	}

	for _, v := range vms {
		if parentCtx.Err() != nil {
			return
		}

		vm, err := resolveVM(parentCtx, vmNodes, v.ID)
		if err != nil {
			logger.Error("Can't configure VM", "vmid", v.ID, "err", err)

			continue
		}

		// A backup of a stopped VM makes Proxmox report it as running while it
		// holds the backup lock. Wait for the lock to be released.
		if vm.Lock != "" || vm.VirtualMachineConfig.Lock != "" {
			logger.Info("VM is locked in Proxmox, retrying configuration later", "vmid", v.ID, "lock", vm.Lock, "config_lock", vm.VirtualMachineConfig.Lock)

			continue
		}

		if cClone.UserVMNames && vm.VirtualMachineConfig.Name != v.Name {
			err = configureVM(parentCtx, vm, gprox.VirtualMachineOption{Name: "name", Value: v.Name})
			if err != nil {
				logger.Error("failed to set name on VM", "vmid", v.ID, "err", err)

				continue
			}

			// The name is the hostname given by cloud-init
			ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
			err = vm.RegenerateCloudInitImage(ctx)

			cancel()

			if err != nil {
				logger.Error("failed to regenerate cloud-init image of VM", "vmid", v.ID, "err", err)

				continue
			}
		}

		// Proxmox applies a change to cores or memory of a running VM only at
		// the next cold start. Resizes are accepted only for stopped VMs
		if vm.Status != string(VMStatusStopped) {
			logger.Warn("VM is not stopped in Proxmox, resize cancelled", "vmid", v.ID, "status", vm.Status)

			err = syncVMResourcesFromProxmox(&v, vm)
			if err != nil {
				// The status stays 'pre-configuring', so the cancellation is retried.
				logger.Error("failed to update resources of VM", "vmid", v.ID, "err", err)

				continue
			}

			// Status to write in the row. The VM is not stopped here.
			newStatus := VMStatusUnknown
			if vm.Status == string(VMStatusRunning) || vm.Status == string(VMStatusPaused) {
				newStatus = VMStatus(vm.Status)
			}

			setDBVMStatus(v.ID, newStatus)

			continue
		}

		logger.Debug("Configuring VM", "vmid", v.ID)

		if vm.VirtualMachineConfig.Cores != int(v.Cores) {
			coresOption := gprox.VirtualMachineOption{
				Name:  "cores",
				Value: v.Cores,
			}

			err = configureVM(parentCtx, vm, coresOption)
			if err != nil {
				logger.Error("failed to set cores on VM", "vmid", v.ID, "err", err)

				continue
			}
		}

		if uint(vm.VirtualMachineConfig.Memory) != v.RAM {
			ramOption := gprox.VirtualMachineOption{
				Name:  "memory",
				Value: v.RAM,
			}

			err = configureVM(parentCtx, vm, ramOption)
			if err != nil {
				logger.Error("failed to set ram on VM", "vmid", v.ID, "err", err)

				continue
			}
		}

		scsi0, ok := vm.VirtualMachineConfig.SCSIs["scsi0"]
		if !ok {
			logger.Error("failed to find SCSI0 on VM", "vmid", v.ID)

			continue
		}

		size, err := getSizeFromStorageString(scsi0)
		if err != nil {
			logger.Error("Failed to parse storage on SCSI0", "vmid", v.ID, "scsi0", scsi0, "error", err)

			continue
		}

		if size < v.Disk {
			diff := v.Disk - size

			err = runTask(parentCtx, func(ctx context.Context) (*gprox.Task, error) {
				return vm.ResizeDisk(ctx, "scsi0", fmt.Sprintf("+%dG", diff))
			})
			if err != nil {
				logger.Error("failed to resize disk on VM", "vmid", v.ID, "err", err)

				continue
			}
		}

		// The keys are applied before the VM can be started
		keys, hash, err := vmSSHKeys(&v)
		if err != nil {
			logger.Error("failed to get SSH keys of VM", "vmid", v.ID, "err", err)

			continue
		}

		err = applySSHKeys(parentCtx, vm, &v, keys, hash)
		if err != nil {
			logger.Error("failed to apply SSH keys to VM", "vmid", v.ID, "err", err)

			continue
		}

		// A VM reaches this point only if Proxmox reports it stopped
		setDBVMStatus(v.ID, VMStatusStopped)

		logger.Debug("VM configured", "vm", vm)
	}
}

// syncVMResourcesFromProxmox sets the cores, RAM and disk of the DB row to what
// the VM has in Proxmox. It is for a VM where Proxmox, not the DB, is the
// source of truth, such as a VM that is not stopped and so cannot be
// reconfigured. Cores and RAM take the larger of the config (which may include
// pending changes) and the values the running VM uses, so the DB never counts
// less than what runs.
func syncVMResourcesFromProxmox(v *db.VM, vm *gprox.VirtualMachine) error {
	cores := uint(max(vm.VirtualMachineConfig.Cores, vm.CPUs))
	ram := max(uint(vm.VirtualMachineConfig.Memory), uint(vm.MaxMem/(1024*1024)))
	disk := v.Disk

	scsi0, ok := vm.VirtualMachineConfig.SCSIs["scsi0"]
	if ok {
		size, err := getSizeFromStorageString(scsi0)
		if err != nil {
			logger.Error("Failed to parse storage on SCSI0, keeping disk size of DB", "vmid", v.ID, "scsi0", scsi0, "error", err)
		} else {
			disk = size
		}
	} else {
		logger.Error("failed to find SCSI0 on VM, keeping disk size of DB", "vmid", v.ID)
	}

	if cores == v.Cores && ram == v.RAM && disk == v.Disk {
		return nil
	}

	logger.Warn("VM resources in Proxmox differ from DB, updating DB", "vmid", v.ID,
		"db_cores", v.Cores, "db_ram", v.RAM, "db_disk", v.Disk, "cores", cores, "ram", ram, "disk", disk)

	err := db.UpdateVMResources(v.ID, cores, ram, disk)
	if err != nil {
		return fmt.Errorf("failed to update resources of VM %d in DB: %w", v.ID, err)
	}

	return nil
}

// updateVMs updates the status of VMs in the database based on their current status in Proxmox.
func updateVMs(parentCtx context.Context, cluster *gprox.Cluster) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Updating VMs in worker")

	resources, err := getProxmoxResources(parentCtx, cluster, "vm")
	if err != nil {
		logger.Error("failed to get Proxmox resources", "error", err)

		return
	}

	updateVMsActive(parentCtx, resources)

	// Sometimes the server could be restarted while VMs are being created or
	// deleted, leaving some VMs in 'creating' or 'deleting' status.
	// For 'creating' VMs, if they are found on Proxmox, we set them to
	// 'pre-configuring', otherwise we set them to 'pre-creating' to trigger a creation.
	// For 'deleting' VMs, if they are not found on Proxmox, we delete them from the DB,
	// otherwise we set them to 'pre-deleting' to trigger a deletion.
	updateVMsCreatingDeleting(parentCtx, resources)

	// For 'configuring' we just put them to 'pre-configuring' to trigger a
	// reconfiguration.
	updateVMsConfiguring()
}

func updateVMsActive(parentCtx context.Context, resources []*gprox.ClusterResource) {
	allVMStatus := []string{string(VMStatusRunning), string(VMStatusStopped), string(VMStatusPaused)}

	activeVMs, err := db.GetAllActiveVMsWithUnknown()
	if err != nil {
		logger.Error("Can't get active VMs from DB", "err", err)

		return
	}

	vmMap := make(map[uint64]*db.VM)
	for i := range activeVMs {
		vmMap[activeVMs[i].ID] = &activeVMs[i]
	}

	for _, r := range resources {
		if r.Type != "qemu" {
			continue
		}

		// Check if the vm is managed by sasso, if not ignore
		vm, ok := vmMap[r.VMID]
		if !ok {
			continue
		}

		recognised := slices.Contains(allVMStatus, r.Status)
		if recognised {
			delete(vmStatusTimeMap, r.VMID)
		}

		switch {
		case vm.Status == string(VMStatusUnknown) && recognised:
			adoptUnknownVM(parentCtx, vm, r)
		case !recognised:
			trackUnrecognisedStatus(parentCtx, vm, r)
		case r.Status != vm.Status &&
			vm.UpdatedAt.Before(time.Now().Add(-1*time.Minute)) && // Avoid status flapping right after a status change from the APIs
			vmLastTimePrelaunchMap[r.VMID].Before(time.Now().Add(-5*time.Minute)): // Avoid status flapping right after a prelaunch
			applyStatusDrift(vm, r)
		}
	}

	markMissingVMsUnknown(activeVMs, resources)
}

// adoptUnknownVM sets an unknown VM to its Proxmox status if the VM on
// Proxmox carries the marker of this row.
func adoptUnknownVM(parentCtx context.Context, vm *db.VM, r *gprox.ClusterResource) {
	matches, err := vmHasMarker(parentCtx, r.Node, vm)
	if err != nil {
		logger.Error("failed to check identity of VM with unknown status", "vmid", r.VMID, "node", r.Node, "err", err)

		return
	}

	if !matches {
		logger.Warn("VM on Proxmox was not created by sasso for this row, leaving status unknown", "vmid", r.VMID, "node", r.Node)

		return
	}

	logger.Warn("VM changed status from unknown to a known status", "vmid", r.VMID, "new_status", r.Status)

	updated, err := db.UpdateVMStatusIfStatus(r.VMID, vm.Status, r.Status)
	if err != nil {
		logger.Error("failed to update status of VM", "vmid", r.VMID, "new_status", r.Status, "err", err)
	}

	if updated {
		notifyVMStatusUpdate(vm, r.Status)
	}
}

// trackUnrecognisedStatus sets the VM to unknown once Proxmox has reported
// the same unrecognised status for long enough.
func trackUnrecognisedStatus(parentCtx context.Context, vm *db.VM, r *gprox.ClusterResource) {
	entry, exists := vmStatusTimeMap[r.VMID]

	timeToWait := 1 * time.Minute
	// VMs can be in the 'prelaunch' status during a backup, so we give it more time
	// before setting the status to unknown
	if exists && entry.Value == "prelaunch" {
		timeToWait = 5 * time.Minute
	}

	if r.Status == "prelaunch" {
		vmLastTimePrelaunchMap[r.VMID] = time.Now()

		// A backup of a stopped VM keeps it in prelaunch for the whole backup
		backingUp, err := vmLockedForBackup(parentCtx, r.Node, r.VMID)
		if err != nil {
			logger.Error("failed to check if VM in prelaunch is being backed up", "vmid", r.VMID, "node", r.Node, "err", err)
		}

		if backingUp {
			delete(vmStatusTimeMap, r.VMID)

			return
		}
	}

	if !exists || entry.Value != r.Status {
		vmStatusTimeMap[r.VMID] = stringTime{Value: r.Status, Time: time.Now()}

		return
	}

	if time.Since(entry.Time) <= timeToWait {
		return
	}

	logger.Error("VM status unrecognised, setting status to unknown", "vmid", r.VMID, "new_status", r.Status, "old_status", vm.Status)

	updated, err := db.UpdateVMStatusIfStatus(r.VMID, vm.Status, string(VMStatusUnknown))
	if err != nil {
		logger.Error("failed to update status of VM", "vmid", r.VMID, "new_status", VMStatusUnknown, "err", err)
	}

	delete(vmStatusTimeMap, r.VMID)

	if updated {
		notifyVMStatusUpdate(vm, string(VMStatusUnknown))
	}
}

func vmLockedForBackup(parentCtx context.Context, nodeName string, vmid uint64) (bool, error) {
	node, err := getProxmoxNode(parentCtx, client, nodeName)
	if err != nil {
		return false, err
	}

	vm, err := getProxmoxVM(parentCtx, node, int(vmid))
	if err != nil {
		return false, err
	}

	return vm.VirtualMachineConfig.Lock == "backup", nil
}

// applyStatusDrift sets the VM to the recognised status Proxmox reports
func applyStatusDrift(vm *db.VM, r *gprox.ClusterResource) {
	logger.Warn("VM changed status on proxmox unexpectedly", "vmid", r.VMID, "new_status", r.Status, "old_status", vm.Status)

	updated, err := db.UpdateVMStatusIfStatus(r.VMID, vm.Status, r.Status)
	if err != nil {
		logger.Error("failed to update status of VM", "vmid", r.VMID, "new_status", r.Status, "err", err)
	}

	if updated {
		notifyVMStatusUpdate(vm, r.Status)
	}
}

func markMissingVMsUnknown(activeVMs []db.VM, resources []*gprox.ClusterResource) {
	proxmoxVmsIDs := make([]uint64, 0, len(resources))
	for _, r := range resources {
		proxmoxVmsIDs = append(proxmoxVmsIDs, r.VMID)
	}

	slices.Sort(proxmoxVmsIDs)

	for i := range activeVMs {
		vmid := activeVMs[i].ID

		_, found := slices.BinarySearch(proxmoxVmsIDs, vmid)
		if found {
			continue
		}

		if activeVMs[i].Status == string(VMStatusUnknown) {
			continue
		}

		logger.Error("VM not found on proxmox but is on sasso. Setting status to unknown", "vmid", vmid, "status", activeVMs[i].Status)

		_, err := db.UpdateVMStatusIfStatus(vmid, activeVMs[i].Status, string(VMStatusUnknown))
		if err != nil {
			logger.Error("failed to update status of VM", "vmid", vmid, "new_status", VMStatusUnknown, "err", err)
		}
	}
}

func updateVMsCreatingDeleting(parentCtx context.Context, resources []*gprox.ClusterResource) {
	// We map resources by VMID for easier access
	vmidToResource := make(map[uint64]*gprox.ClusterResource)

	for _, r := range resources {
		if r.Type != "qemu" {
			continue
		}

		vmidToResource[r.VMID] = r
	}

	creatingVMs, err := db.GetVMsWithStatus(string(VMStatusCreating))
	if err != nil {
		logger.Error("failed to get VMs with 'creating' status", "error", err)

		return
	}

	for _, v := range creatingVMs {
		r, ok := vmidToResource[v.ID]
		if !ok {
			logger.Warn("VM in 'creating' status not found in Proxmox. Setting status to 'pre-creating'", "vmid", v.ID)

			setDBVMStatus(v.ID, VMStatusPreCreating)

			continue
		}

		matches, err := vmHasMarker(parentCtx, r.Node, &v)
		if err != nil {
			logger.Error("failed to check identity of VM in 'creating' status", "vmid", v.ID, "node", r.Node, "err", err)

			continue
		}

		if !matches {
			logger.Error("VM in 'creating' status found in Proxmox but not created by sasso for this row. Setting status to 'unknown'", "vmid", v.ID, "node", r.Node)

			setDBVMStatus(v.ID, VMStatusUnknown)

			continue
		}

		logger.Info("VM in 'creating' status found in Proxmox. Setting status to 'pre-configuring'", "vmid", v.ID)

		setDBVMStatus(v.ID, VMStatusPreConfiguring)
	}

	deletingVMs, err := db.GetVMsWithStatus(string(VMStatusDeleting))
	if err != nil {
		logger.Error("failed to get VMs with 'deleting' status", "error", err)

		return
	}

	for _, v := range deletingVMs {
		_, ok := vmidToResource[v.ID]
		if !ok {
			logger.Info("VM in 'deleting' status not found in Proxmox. Deleting from DB", "vmid", v.ID)

			err := db.DeleteVMByID(v.ID)
			if err != nil {
				logger.Error("failed to delete VM from DB", "vmid", v.ID, "err", err)
			}

			continue
		}

		logger.Warn("VM in 'deleting' status found in Proxmox. Setting status to 'pre-deleting' to trigger deletion", "vmid", v.ID)

		setDBVMStatus(v.ID, VMStatusPreDeleting)
	}
}

func updateVMsConfiguring() {
	configuringVMs, err := db.GetVMsWithStatus(string(VMStatusConfiguring))
	if err != nil {
		logger.Error("failed to get VMs with 'configuring' status", "error", err)

		return
	}

	for _, v := range configuringVMs {
		logger.Warn("VM in 'configuring' status found. Setting status to 'pre-configuring' to trigger reconfiguration", "vmid", v.ID)

		setDBVMStatus(v.ID, VMStatusPreConfiguring)
	}
}

// configureSSHKeys applies the SSH keys to the VMs whose keys in the DB differ
// from those last applied. It also compares with Proxmox the keys of
// sshKeysChecksPerCycle VMs per cycle, going through all the VMs in turn, to
// undo changes made outside Sasso.
func configureSSHKeys(parentCtx context.Context, vmNodes map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Configuring SSH keys in worker")

	states := []string{string(VMStatusStopped), string(VMStatusRunning), string(VMStatusPaused)}

	vms, err := db.GetVMsWithStates(states)
	if err != nil {
		logger.Error("failed to get VMs with 'stopped' status", "error", err)

		return
	}

	slices.SortFunc(vms, func(a, b db.VM) int { return cmp.Compare(a.ID, b.ID) })

	start := max(slices.IndexFunc(vms, func(v db.VM) bool { return v.ID > sshKeysCheckCursor }), 0)

	for i := range vms {
		if parentCtx.Err() != nil {
			return
		}

		v := &vms[(start+i)%len(vms)]

		check := i < sshKeysChecksPerCycle
		if check {
			sshKeysCheckCursor = v.ID
		}

		keys, hash, err := vmSSHKeys(v)
		if err != nil {
			logger.Error("failed to get SSH keys of VM", "vmid", v.ID, "err", err)

			continue
		}

		if v.SSHKeysApplied != nil && *v.SSHKeysApplied == hash {
			if !check {
				continue
			}

			nodeName, ok := vmNodes[v.ID]
			if !ok {
				logger.Error("Can't check SSH keys of VM, VM not found on cluster resources", "vmid", v.ID)

				continue
			}

			var config gprox.VirtualMachineConfig

			ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
			err = client.Get(ctx, fmt.Sprintf("/nodes/%s/qemu/%d/config", nodeName, v.ID), &config)

			cancel()

			if err != nil {
				logger.Error("failed to get config of VM", "vmid", v.ID, "err", err)

				continue
			}

			if config.SSHKeys == keys {
				continue
			}

			logger.Warn("SSH keys of VM changed in Proxmox, applying them again", "vmid", v.ID)

			// A failed apply is then retried every cycle, not at the next check
			err = db.UpdateVMSSHKeysApplied(v.ID, nil)
			if err != nil {
				logger.Error("failed to reset applied SSH keys of VM", "vmid", v.ID, "err", err)
			}
		}

		vm, err := resolveVM(parentCtx, vmNodes, v.ID)
		if err != nil {
			logger.Error("Can't configure SSH keys of VM", "vmid", v.ID, "err", err)

			continue
		}

		err = applySSHKeys(parentCtx, vm, v, keys, hash)
		if err != nil {
			logger.Error("failed to apply SSH keys to VM", "vmid", v.ID, "err", err)
		}
	}
}

// vmSSHKeys returns the cloud-init sshkeys value that v must have, encoded as
// Proxmox stores it, and its SHA-256.
func vmSSHKeys(v *db.VM) (keys, hash string, err error) {
	var sshKeys []db.SSHKey

	if v.OwnerType == "Group" {
		sshKeys, err = db.GetSSHKeysByGroupID(v.OwnerID)
	} else {
		sshKeys, err = db.GetSSHKeysByUserID(v.OwnerID)
	}

	if err != nil {
		return "", "", err
	}

	if v.IncludeGlobalSSHKeys {
		globalKeys, err := db.GetGlobalSSHKeys()
		if err != nil {
			return "", "", err
		}

		sshKeys = append(sshKeys, globalKeys...)
	}

	var b strings.Builder
	for i := range sshKeys {
		_, _ = b.WriteString(sshKeys[i].Key + "\n")
	}

	keys = strings.ReplaceAll(url.QueryEscape(b.String()), "+", "%20")

	return keys, fmt.Sprintf("%x", sha256.Sum256([]byte(keys))), nil
}

// applySSHKeys sets keys in the cloud-init config of vm, regenerates its
// cloud-init image and records hash as applied to v.
func applySSHKeys(parentCtx context.Context, vm *gprox.VirtualMachine, v *db.VM, keys, hash string) error {
	changed := v.SSHKeysApplied == nil || *v.SSHKeysApplied != hash
	if !changed && vm.VirtualMachineConfig.SSHKeys == keys {
		return nil
	}

	if vm.VirtualMachineConfig.SSHKeys != keys {
		option := gprox.VirtualMachineOption{Name: "sshkeys", Value: keys}
		if keys == "" {
			option = gprox.VirtualMachineOption{Name: "delete", Value: "sshkeys"}
		}

		err := configureVM(parentCtx, vm, option)
		if err != nil {
			return fmt.Errorf("failed to set SSH keys: %w", err)
		}
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	err := vm.RegenerateCloudInitImage(ctx)

	cancel()

	if err != nil {
		return fmt.Errorf("failed to regenerate cloud-init image: %w", err)
	}

	err = db.UpdateVMSSHKeysApplied(v.ID, &hash)
	if err != nil {
		return err
	}

	if changed && v.SSHKeysApplied != nil && v.OwnerType == "Group" {
		err = notify.SendSSHKeysChangedOnVMToGroup(v.OwnerID, v.Name)
		if err != nil {
			logger.Error("failed to send SSH keys changed notification to group", "vmid", v.ID, "err", err)
		}
	}

	return nil
}

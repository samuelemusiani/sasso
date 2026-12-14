package proxmox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

	// Last time a VM failed to change status. This is used in the
	// enforceVMLifetimes function
	vmFailedChangeStatus = make(map[uint64]time.Time)

	lastConfigureSSHKeysTime time.Time
)

func Worker(ctx context.Context) {
	select {
	case <-ctx.Done():
		logger.Info("Proxmox worker shutting down")

		return
	case <-time.After(10 * time.Second):
		// Just a small delay to let other components start
	}

	logger.Info("Proxmox worker started")

	go objectCounterWorker(ctx)

	var (
		timeToWait time.Duration
		elapsed    time.Duration
	)

	for {
		if !isProxmoxReachable {
			timeToWait = 20 * time.Second
		} else {
			if elapsed < 10*time.Second {
				timeToWait = 10*time.Second - elapsed
			} else {
				timeToWait = 1
			}
		}

		// Handle graceful shutdown at the start of each cycle
		select {
		case <-time.After(timeToWait):
		case <-ctx.Done():
			logger.Info("Proxmox worker shutting down")

			return
		}

		if !isProxmoxReachable {
			continue
		}

		now := time.Now()

		cluster, err := getProxmoxCluster(ctx, client)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("failed to get Proxmox cluster in main worker", "error", err)

			continue
		}

		workerCycleDurationObserve("create_vnets", func() { createVNets(ctx, cluster) })
		workerCycleDurationObserve("delete_vnets", func() { deleteVNets(ctx, cluster) })
		workerCycleDurationObserve("configure_vnets", func() { configureVNets(ctx, cluster) })
		workerCycleDurationObserve("update_vnets", func() { updateVNets(ctx, cluster) })

		workerCycleDurationObserve("create_vms", func() { createVMs(ctx, cluster) })
		workerCycleDurationObserve("update_vms", func() { updateVMs(ctx, cluster) })

		workerCycleDurationObserve("lifetime_vms", func() { enforceVMLifetimes(ctx) })

		vmNodes, err := mapVMIDToProxmoxNodes(ctx, cluster)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("failed to map VMID to Proxmox nodes", "error", err)

			continue
		}

		workerCycleDurationObserve("delete_vms", func() { deleteVMs(ctx, vmNodes) })
		workerCycleDurationObserve("configure_ssh_keys", func() { configureSSHKeys(ctx, vmNodes) })
		workerCycleDurationObserve("configure_vms", func() { configureVMs(ctx, vmNodes) })

		workerCycleDurationObserve("delete_interfaces", func() { deleteInterfaces(ctx, vmNodes) })
		workerCycleDurationObserve("create_interfaces", func() { createInterfaces(ctx, vmNodes) })
		workerCycleDurationObserve("configure_interfaces", func() { configureInterfaces(ctx, vmNodes) })

		workerCycleDurationObserve("delete_backups", func() { deleteBackups(ctx, vmNodes) })
		workerCycleDurationObserve("restore_backups", func() { restoreBackups(ctx, vmNodes) })
		workerCycleDurationObserve("create_backups", func() { createBackups(ctx, vmNodes) })

		elapsed = time.Since(now)
		workerCycleDuration.Observe(elapsed.Seconds())
	}
}

// objectCounterWorker is a worker that periodically counts the number of VMs,
// interfaces, VNets and port forwards in the database and updates the
// corresponding prometheus metrics.
func objectCounterWorker(ctx context.Context) {
	logger.Info("Proxmox object counter worker started")

	for {
		select {
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
			logger.Info("Proxmox object counter worker shutting down")

			return
		}

		objectCountHelper()
	}
}

func objectCountHelper() {
	vmsCount, err := db.CountVMsWithStates()
	if err != nil {
		logger.Error("failed to count VMs in DB", "error", err)
	} else {
		for _, vc := range vmsCount {
			objectCountSet("vms", vc.Status, vc.Count)
		}

		// As the DB do not report states with 0 count, we need to set them manually
		for _, status := range AllVMStates {
			s := string(status)
			if !slices.ContainsFunc(vmsCount, func(vc db.StatusCount) bool { return vc.Status == s }) {
				objectCountSet("vms", s, 0)
			}
		}
	}

	interfacesCount, err := db.CountInterfacesWithStates()
	if err != nil {
		logger.Error("failed to count interfaces in DB", "error", err)
	} else {
		for _, ic := range interfacesCount {
			objectCountSet("interfaces", ic.Status, ic.Count)
		}

		for _, status := range AllInterfaceStates {
			s := string(status)
			if !slices.ContainsFunc(interfacesCount, func(ic db.StatusCount) bool { return ic.Status == s }) {
				objectCountSet("interfaces", s, 0)
			}
		}
	}

	netsCount, err := db.CountNetsWithStates()
	if err != nil {
		logger.Error("failed to count VNets in DB", "error", err)
	} else {
		for _, nc := range netsCount {
			objectCountSet("vnets", nc.Status, nc.Count)
		}

		for _, status := range AllNetStates {
			s := string(status)
			if !slices.ContainsFunc(netsCount, func(nc db.StatusCount) bool { return nc.Status == s }) {
				objectCountSet("vnets", s, 0)
			}
		}
	}

	countPortFowards, err := db.CountPortForwardsWithStates()
	if err != nil {
		logger.Error("failed to count port forwards in DB", "error", err)
	} else {
		approvedCount, notApprovedCount := int64(0), int64(0)

		for _, pfc := range countPortFowards {
			switch pfc.Status {
			case "false":
				notApprovedCount = pfc.Count
			case "true":
				approvedCount = pfc.Count
			}
		}

		objectCountSet("port_forwards", "approved", approvedCount)
		objectCountSet("port_forwards", "not_approved", notApprovedCount)
	}
}

func createVNets(parentCtx context.Context, cluster *gprox.Cluster) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Creating VNets in worker")

	vnets, err := db.GetVNetsWithStatus(string(VMStatusPreCreating))
	if err != nil {
		logger.Error("failed to get VNets with 'pre-creating' status", "error", err)

		return
	}

	if len(vnets) == 0 {
		return
	}

	created := make([]db.Net, 0, len(vnets))

	for _, v := range vnets {
		options := &gprox.VNetOptions{
			Name:      v.Name,
			Zone:      cNetwork.SDNZone,
			Tag:       v.Tag,
			VlanAware: v.VlanAware,
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		err := cluster.NewSDNVNet(ctx, options)

		cancel()

		if err != nil {
			logger.Error("failed to create VNet in Proxmox", "vnet", v.Name, "error", err)

			continue
		}

		created = append(created, v)

		err = db.UpdateVNetStatus(v.ID, string(VNetStatusCreating))
		if err != nil {
			logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusCreating, "err", err)
		}
	}

	if len(created) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	task, err := cluster.SDNApply(ctx)

	cancel()

	if err != nil {
		logger.Error("failed to apply SDN changes in Proxmox", "error", err)

		return
	}

	isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, task)
	if err != nil {
		logger.Error("failed to wait for Proxmox task completion", "error", err)

		return
	}

	if !isSuccessful {
		logger.Error("failed to apply SDN changes in Proxmox")

		for _, v := range created {
			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}
		}

		return
	}

	logger.Debug("SDN changes applied successfully")

	for _, v := range created {
		err = db.UpdateVNetStatus(v.ID, string(VNetStatusReady))
		if err != nil {
			logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusReady, "err", err)
		}
	}
}

func deleteVNets(parentCtx context.Context, cluster *gprox.Cluster) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Deleting VNets in worker")

	vnets, err := db.GetVNetsWithStatus(string(VNetStatusPreDeleting))
	if err != nil {
		logger.Error("failed to get VNets with 'pre-deleting' status", "error", err)

		return
	}

	if len(vnets) == 0 {
		return
	}

	// Proxmox deletes a VNet even if a VM config still uses it as bridge
	resources, err := getProxmoxResources(parentCtx, cluster, "vm")
	if err != nil {
		logger.Error("failed to get Proxmox cluster resources, not deleting VNets", "error", err)

		return
	}

	bridgeUsers := make(map[string][]uint64)
	nodes := make(map[string]*gprox.Node)

	var unreadable []uint64

	for _, r := range resources {
		if r.Type != "qemu" {
			continue
		}

		node, ok := nodes[r.Node]
		if !ok {
			node, err = getProxmoxNode(parentCtx, client, r.Node)
			if err != nil {
				logger.Error("failed to get Proxmox node", "node", r.Node, "error", err)

				unreadable = append(unreadable, r.VMID)

				continue
			}

			nodes[r.Node] = node
		}

		vm, err := getProxmoxVM(parentCtx, node, int(r.VMID))
		if err != nil {
			logger.Error("failed to get Proxmox VM", "vmid", r.VMID, "error", err)

			unreadable = append(unreadable, r.VMID)

			continue
		}

		for _, n := range vm.VirtualMachineConfig.Nets {
			for part := range strings.SplitSeq(n, ",") {
				if bridge, found := strings.CutPrefix(part, "bridge="); found {
					bridgeUsers[bridge] = append(bridgeUsers[bridge], r.VMID)
				}
			}
		}
	}

	// A node that is down makes the configs of its VMs unreadable, so no VNet
	// is deleted until it is back. Accepted for now.
	if len(unreadable) > 0 {
		logger.Error("Can't read the config of some VMs, not deleting VNets", "vmids", unreadable)

		return
	}

	deleted := make([]db.Net, 0, len(vnets))

	for _, v := range vnets {
		if vmids, ok := bridgeUsers[v.Name]; ok {
			logger.Error("VNet is still used by VMs on Proxmox, not deleting it", "vnet", v.Name, "vmids", vmids)

			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		err := cluster.DeleteSDNVNet(ctx, v.Name)

		cancel()

		if err != nil {
			logger.Error("failed to delete VNet from Proxmox", "vnet", v.Name, "error", err)

			continue
		}

		deleted = append(deleted, v)

		err = db.UpdateVNetStatus(v.ID, string(VNetStatusDeleting))
		if err != nil {
			logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusDeleting, "err", err)
		}
	}

	if len(deleted) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	task, err := cluster.SDNApply(ctx)

	cancel()

	if err != nil {
		logger.Error("failed to apply SDN changes in Proxmox", "error", err)

		return
	}

	isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, task)
	if err != nil {
		logger.Error("failed to wait for Proxmox task completion", "error", err)

		return
	}

	if isSuccessful {
		logger.Debug("SDN changes applied successfully")

		for _, v := range deleted {
			err = db.DeleteNetByID(v.ID)
			if err != nil {
				logger.Error("failed to delete VNet from DB", "vnet", v.Name, "err", err)
			}
		}
	} else {
		logger.Error("failed to apply SDN changes in Proxmox")

		for _, v := range deleted {
			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}
		}
	}
}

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

			err = db.UpdateVMStatus(v.ID, string(VMStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusUnknown, "err", err)
			}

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

		err = db.UpdateVMStatus(v.ID, string(VMStatusCreating))
		if err != nil {
			logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusCreating, "err", err)
		}

		isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, task)
		if err != nil {
			logger.Error("failed to wait for Proxmox task completion", "err", err, "vmid", v.ID)

			continue
		}

		if isSuccessful {
			err = db.UpdateVMStatus(v.ID, string(VMStatusPreConfiguring))
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusStopped, "err", err)
			}
		} else {
			// We could set the status as pre-creating to trigger a recreation, but
			// for now we just set it to unknown
			err = db.UpdateVMStatus(v.ID, string(VMStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusUnknown, "err", err)
			}
		}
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

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			continue
		}

		vm, err := getProxmoxVM(parentCtx, node, int(v.ID))
		if err != nil {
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
			ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
			task, err := vm.Stop(ctx)

			cancel()

			if err != nil {
				logger.Error("Can't stop VM before deletion", "err", err, "vmid", v.ID)

				continue
			}

			isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, task)
			if err != nil {
				logger.Error("Can't wait for stop VM task completion", "err", err, "vmid", v.ID)

				continue
			}

			if !isSuccessful {
				logger.Error("Can't stop VM before deletion", "vmid", v.ID)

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

		err = db.UpdateVMStatus(v.ID, string(VMStatusDeleting))
		if err != nil {
			logger.Warn("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusDeleting, "err", err)
		}

		isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, task)
		if err != nil {
			logger.Error("failed to wait for Proxmox task completion", "err", err, "vmid", v.ID)

			continue
		}

		cancel()

		if isSuccessful {
			err = db.DeleteVMByID(v.ID)
			if err != nil {
				logger.Error("failed to delete VM", "vmid", v.ID, "err", err)
			}
		} else {
			// We could set the status as pre-creating to trigger a recreation, but
			// for now we just set it to unknown
			err = db.UpdateVMStatus(v.ID, string(VMStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusUnknown, "err", err)
			}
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

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		t, err := storage.DeleteContent(ctx, b.Volid)

		cancel()

		if err != nil {
			return fmt.Errorf("failed to delete backup %s: %w", b.Volid, err)
		}

		isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, t)
		if err != nil {
			return fmt.Errorf("failed to delete backup %s: %w", b.Volid, err)
		}

		if !isSuccessful {
			return fmt.Errorf("task deleting backup %s failed", b.Volid)
		}

		logger.Info("Deleted backup of deleted VM", "vmid", v.ID, "volid", b.Volid)
	}

	return nil
}

func configureVNets(parentCtx context.Context, cluster *gprox.Cluster) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Configuring VNets in worker")

	vnets, err := db.GetVNetsWithStatus(string(VNetStatusReconfiguring))
	if err != nil {
		logger.Error("failed to get VNets with status", "status", VNetStatusReconfiguring, "error", err)

		return
	}

	if len(vnets) == 0 {
		return
	}

	updated := make([]db.Net, 0, len(vnets))

	for _, v := range vnets {
		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		vnet, err := cluster.SDNVNet(ctx, v.Name)

		cancel()

		if err != nil {
			logger.Error("failed to get VNet from Proxmox", "vnet", v.Name, "error", err)

			continue
		}

		if v.VlanAware {
			vnet.VlanAware = 1
		} else {
			vnet.VlanAware = 0
		}

		ctx, cancel = context.WithTimeout(parentCtx, 10*time.Second)
		err = cluster.UpdateSDNVNet(ctx, vnet)

		cancel()

		if err != nil {
			logger.Error("failed to update VNet in Proxmox", "vnet", v.Name, "error", err)

			continue
		}

		updated = append(updated, v)
	}

	if len(updated) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	task, err := cluster.SDNApply(ctx)

	cancel()

	if err != nil {
		logger.Error("failed to apply SDN changes in Proxmox", "error", err)

		return
	}

	isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, task)
	if err != nil {
		logger.Error("failed to wait for Proxmox task completion", "error", err)

		return
	}

	if isSuccessful {
		logger.Debug("SDN changes applied successfully")

		for _, v := range updated {
			err = db.UpdateVNetStatus(v.ID, string(VNetStatusReady))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusReady, "err", err)
			}
		}
	} else {
		logger.Error("failed to apply SDN changes in Proxmox")

		for _, v := range updated {
			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}
		}
	}
}

func updateVNets(parentCtx context.Context, cluster *gprox.Cluster) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Updating VNets in worker")

	dbVNetsReady, err := db.GetVNetsWithStatus(string(VNetStatusReady))
	if err != nil {
		logger.Error("failed to get VNets with 'ready' status", "error", err)

		return
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	pVNets, err := cluster.SDNVNets(ctx)

	cancel()

	if err != nil {
		logger.Error("failed to get VNets from Proxmox", "error", err)

		return
	}

	mapVnetsFunc := func(vnets []*gprox.VNet) map[string]*gprox.VNet {
		// Allow index proxmox VNets by name
		nameToPVNet := make(map[string]*gprox.VNet)
		for _, pn := range vnets {
			nameToPVNet[pn.Name] = pn
		}

		return nameToPVNet
	}

	nameToPVNet := mapVnetsFunc(pVNets)

	for _, v := range dbVNetsReady {
		pvn, ok := nameToPVNet[v.Name]
		if !ok {
			logger.Warn("VNet not found in Proxmox. Setting status to unknown", "vnet", v.Name)

			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}

			continue
		}

		if pvn.Tag != v.Tag {
			logger.Warn("VNet tag mismatch. Setting status to unknown", "vnet", v.Name, "db_tag", v.Tag, "proxmox_tag", pvn.Tag)

			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}

			continue
		}

		intToBool := func(i int) bool {
			return i == 1
		}

		if v.VlanAware != intToBool(pvn.VlanAware) {
			logger.Warn("VNet vlan_aware mismatch. Setting status to unknown", "vnet", v.Name, "db_vlan_aware", v.VlanAware, "proxmox_vlan_aware", intToBool(pvn.VlanAware))

			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}

			continue
		}
	}

	// Sometimes the server could be restarted while VNets are being created or
	// deleted, leaving some VNets in 'creating' or 'deleting' status.
	// For 'creating' VNets, if they are found on Proxmox, we set them to 'ready',
	// otherwise we set them to 'pre-creating' to trigger a creation.
	// For 'deleting' VNets, if they are not found on Proxmox, we delete them from the DB,
	// otherwise we set them to 'pre-deleting' to trigger a deletion.
	// For both of them if they are found on Proxmox but with different configuration,
	// we set them to 'unknown'.

	ctx, cancel = context.WithTimeout(parentCtx, 10*time.Second)
	pVNets, err = cluster.SDNVNetsWithPending(ctx)

	cancel()

	if err != nil {
		logger.Error("failed to get pending VNets from Proxmox", "error", err)

		return
	}

	nameToPVNet = mapVnetsFunc(pVNets)

	dbVNetsCreating, err := db.GetVNetsWithStatus(string(VNetStatusCreating))
	if err != nil {
		logger.Error("failed to get VNets with 'creating' status", "error", err)

		return
	}

	for _, v := range dbVNetsCreating {
		pvn, ok := nameToPVNet[v.Name]
		if !ok {
			logger.Warn("VNet in 'creating' status not found in Proxmox. Setting status to pre-creating", "vnet", v.Name)

			err = db.UpdateVNetStatus(v.ID, string(VNetStatusPreCreating))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusPreCreating, "err", err)
			}

			continue
		}

		// Empty state means that the VNet is created and applied
		if pvn.Name != v.Name || pvn.Tag != v.Tag || pvn.State != "" {
			logger.Warn("VNet in 'creating' status found in Proxmox. But it has different configuration. Setting status to unknown", "vnet", v.Name, "db_name", v.Name, "proxmox_name", pvn.Name, "db_tag", v.Tag, "proxmox_tag", pvn.Tag)

			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}

			continue
		}

		logger.Info("VNet in 'creating' status found in Proxmox with correct configuration. Setting status to ready", "vnet", v.Name)

		err = db.UpdateVNetStatus(v.ID, string(VNetStatusReady))
		if err != nil {
			logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusReady, "err", err)
		}
	}

	// Handle 'deleting' VNets
	dbVNetsDeleting, err := db.GetVNetsWithStatus(string(VNetStatusDeleting))
	if err != nil {
		logger.Error("failed to get VNets with 'deleting' status", "error", err)

		return
	}

	for _, v := range dbVNetsDeleting {
		pvn, ok := nameToPVNet[v.Name]
		if !ok {
			logger.Info("VNet in 'deleting' status not found in Proxmox. Deleting from DB", "vnet", v.Name)

			err = db.DeleteNetByID(v.ID)
			if err != nil {
				logger.Error("failed to delete VNet from DB", "vnet", v.Name, "err", err)
			}

			continue
		}

		if pvn.Name != v.Name || pvn.Tag != v.Tag {
			logger.Warn("VNet in 'deleting' status found in Proxmox. But it has different configuration. Setting status to unknown", "vnet", v.Name, "db_name", v.Name, "proxmox_name", pvn.Name, "db_tag", v.Tag, "proxmox_tag", pvn.Tag)

			err = db.UpdateVNetStatus(v.ID, string(VNetStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusUnknown, "err", err)
			}

			continue
		}

		logger.Warn("VNet in 'deleting' status found in Proxmox. Setting status to pre-deleting to trigger deletion", "vnet", v.Name)

		err = db.UpdateVNetStatus(v.ID, string(VNetStatusPreDeleting))
		if err != nil {
			logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", VNetStatusPreDeleting, "err", err)
		}
	}
}

// This function configures VMs that are in the 'pre-configuring' status.
// Configuration includes setting the number of cores, RAM and disk size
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

		nodeName, ok := vmNodes[v.ID]
		if !ok {
			logger.Error("Can't configure VM. Not found on cluster resources", "vmid", v.ID)

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			continue
		}

		vm, err := getProxmoxVM(parentCtx, node, int(v.ID))
		if err != nil {
			continue
		}

		// A backup of a stopped VM makes Proxmox report it as running while it
		// holds the backup lock. Wait for the lock to be released.
		if vm.Lock != "" || vm.VirtualMachineConfig.Lock != "" {
			logger.Info("VM is locked in Proxmox, retrying configuration later", "vmid", v.ID, "lock", vm.Lock, "config_lock", vm.VirtualMachineConfig.Lock)

			continue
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
			newStatus := string(VMStatusUnknown)
			if vm.Status == string(VMStatusRunning) || vm.Status == string(VMStatusPaused) {
				newStatus = vm.Status
			}

			err = db.UpdateVMStatus(v.ID, newStatus)
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", newStatus, "err", err)
			}

			continue
		}

		logger.Debug("Configuring VM", "vmid", v.ID)

		if vm.VirtualMachineConfig.Cores != int(v.Cores) {
			coresOption := gprox.VirtualMachineOption{
				Name:  "cores",
				Value: v.Cores,
			}

			isSuccessful, err := configureVM(parentCtx, vm, coresOption)
			if err != nil {
				logger.Error("failed to set cores on VM", "vmid", v.ID, "err", err)

				continue
			}

			logger.Debug("Task finished", "isSuccessful", isSuccessful)

			if !isSuccessful {
				logger.Error("failed to set cores on VM", "vmid", v.ID)
			}
		}

		if uint(vm.VirtualMachineConfig.Memory) != v.RAM {
			ramOption := gprox.VirtualMachineOption{
				Name:  "memory",
				Value: v.RAM,
			}

			isSuccessful, err := configureVM(parentCtx, vm, ramOption)
			if err != nil {
				logger.Error("failed to set ram on VM", "vmid", v.ID, "err", err)

				continue
			}

			logger.Debug("Task finished", "isSuccessful", isSuccessful)

			if !isSuccessful {
				logger.Error("failed to set ram on VM", "vmid", v.ID)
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
			ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
			diff := v.Disk - size
			t, err := vm.ResizeDisk(ctx, "scsi0", fmt.Sprintf("+%dG", diff))

			cancel()

			if err != nil {
				logger.Error("failed to set resize disk on VM", "vmid", v.ID, "error", err)

				continue
			}

			isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, t)
			if err != nil {
				logger.Error("failed to wait for resize disk task completion", "vmid", v.ID, "err", err)

				continue
			}

			logger.Debug("Task finished", "isSuccessful", isSuccessful)

			if !isSuccessful {
				logger.Error("failed to resize disk on VM", "vmid", v.ID)
			}
		}

		// A VM reaches this point only if Proxmox reports it stopped
		err = db.UpdateVMStatus(v.ID, string(VMStatusStopped))
		if err != nil {
			logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusStopped, "err", err)
		}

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

func updateVMsActive(parentCtx context.Context, resources []*gprox.ClusterResource) { //nolint:maintidx
	allVMStatus := []string{string(VMStatusRunning), string(VMStatusStopped), string(VMStatusPaused)}

	activeVMs, err := db.GetAllActiveVMsWithUnknown()
	if err != nil {
		logger.Error("Can't get active VMs from DB", "err", err)

		return
	}

	// Map all vms to a map
	vmMap := make(map[uint64]*db.VM)
	for i := range activeVMs {
		vmMap[activeVMs[i].ID] = &activeVMs[i]
	}

	// Updates all DB VM's status
	for _, r := range resources {
		if r.Type != "qemu" {
			continue
		}

		// Check if the vm is managed by sasso, if not ignore
		vm, ok := vmMap[r.VMID]
		if !ok {
			continue
		}

		statusInSlices := slices.Contains(allVMStatus, r.Status)
		// If the VMs status becomes normal we need to delete it from the map
		if statusInSlices {
			delete(vmStatusTimeMap, r.VMID)
		}

		lastTimeVMWasPrelaunch, hasLastTimeVMWasPrelaunch := vmLastTimePrelaunchMap[r.VMID]
		if !hasLastTimeVMWasPrelaunch {
			lastTimeVMWasPrelaunch = time.Time{}
		}

		switch {
		case vm.Status == string(VMStatusUnknown) && statusInSlices:
			matches, err := vmHasMarker(parentCtx, r.Node, vm)
			if err != nil {
				logger.Error("failed to check identity of VM with unknown status", "vmid", r.VMID, "node", r.Node, "err", err)

				continue
			}

			if !matches {
				logger.Warn("VM on Proxmox was not created by sasso for this row, leaving status unknown", "vmid", r.VMID, "node", r.Node)

				continue
			}

			logger.Warn("VM changed status from unknown to a known status", "vmid", r.VMID, "new_status", r.Status)

			updated, err := db.UpdateVMStatusIfStatus(r.VMID, vm.Status, r.Status)
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", r.VMID, "new_status", r.Status, "err", err)
			}

			if !updated {
				continue
			}

			if vm.OwnerType == "Group" {
				err = notify.SendVMStatusUpdateNotificationToGroup(vm.OwnerID, vm.Name, r.Status)
			} else {
				err = notify.SendVMStatusUpdateNotification(vm.OwnerID, vm.Name, r.Status)
			}

			if err != nil {
				logger.Error("failed to send VM status update notification", "vmid", r.VMID, "new_status", r.Status, "err", err)
			}

			delete(vmStatusTimeMap, r.VMID)
		case !statusInSlices:
			vmStatusTimeMapEntry, exists := vmStatusTimeMap[r.VMID]

			timeToWait := 1 * time.Minute
			// VMs can be in the 'prelaunch' status during a backup, so we give it more time
			// before setting the status to unknown
			if exists && vmStatusTimeMapEntry.Value == "prelaunch" {
				timeToWait = 5 * time.Minute
			}

			if r.Status == "prelaunch" {
				vmLastTimePrelaunchMap[r.VMID] = time.Now()
			}

			if exists && time.Since(vmStatusTimeMapEntry.Time) > timeToWait && vmStatusTimeMapEntry.Value == r.Status {
				logger.Error("VM status unrecognised, setting status to unknown", "vmid", r.VMID, "new_status", r.Status, "old_status", vm.Status)

				updated, err := db.UpdateVMStatusIfStatus(r.VMID, vm.Status, string(VMStatusUnknown))
				if err != nil {
					logger.Error("failed to update status of VM", "vmid", r.VMID, "new_status", VMStatusUnknown, "err", err)
				}

				delete(vmStatusTimeMap, r.VMID)

				if !updated {
					continue
				}

				if vm.OwnerType == "Group" {
					err = notify.SendVMStatusUpdateNotificationToGroup(vm.OwnerID, vm.Name, string(VMStatusUnknown))
				} else {
					err = notify.SendVMStatusUpdateNotification(vm.OwnerID, vm.Name, string(VMStatusUnknown))
				}

				if err != nil {
					logger.Error("failed to send VM status update notification", "vmid", r.VMID, "new_status", VMStatusUnknown, "err", err)
				}
			} else if !exists || vmStatusTimeMapEntry.Value != r.Status {
				t := time.Now()
				// if exists {
				// 	t = vmStatusTimeMapEntry.Time
				// }
				vmStatusTimeMap[r.VMID] = stringTime{
					Value: r.Status,
					Time:  t,
				}
			}
		case r.Status != vm.Status &&
			vm.UpdatedAt.Before(time.Now().Add(-1*time.Minute)) && // Avoid status flapping right after a status change from the APIs
			lastTimeVMWasPrelaunch.Before(time.Now().Add(-5*time.Minute)): // Avoid status flapping right after a prelaunch
			logger.Warn("VM changed status on proxmox unexpectedly", "vmid", r.VMID, "new_status", r.Status, "old_status", vm.Status)

			status := r.Status
			if !statusInSlices {
				logger.Error("VM status not recognised, setting status to unknown", "vmid", r.VMID, "new_status", r.Status, "old_status", vm.Status)

				status = string(VMStatusUnknown)
			}

			delete(vmStatusTimeMap, r.VMID)

			updated, err := db.UpdateVMStatusIfStatus(r.VMID, vm.Status, status)
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", r.VMID, "new_status", status, "err", err)
			}

			if !updated {
				continue
			}

			if vm.OwnerType == "Group" {
				err = notify.SendVMStatusUpdateNotificationToGroup(vm.OwnerID, vm.Name, status)
			} else {
				err = notify.SendVMStatusUpdateNotification(vm.OwnerID, vm.Name, status)
			}

			if err != nil {
				logger.Error("failed to send VM status update notification", "vmid", r.VMID, "new_status", status, "err", err)
			}
		}
	}

	// Check if some VM that should be in proxmox is not present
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

			err := db.UpdateVMStatus(v.ID, string(VMStatusPreCreating))
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusPreCreating, "err", err)
			}

			continue
		}

		matches, err := vmHasMarker(parentCtx, r.Node, &v)
		if err != nil {
			logger.Error("failed to check identity of VM in 'creating' status", "vmid", v.ID, "node", r.Node, "err", err)

			continue
		}

		if !matches {
			logger.Error("VM in 'creating' status found in Proxmox but not created by sasso for this row. Setting status to 'unknown'", "vmid", v.ID, "node", r.Node)

			err = db.UpdateVMStatus(v.ID, string(VMStatusUnknown))
			if err != nil {
				logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusUnknown, "err", err)
			}

			continue
		}

		logger.Info("VM in 'creating' status found in Proxmox. Setting status to 'pre-configuring'", "vmid", v.ID)

		err = db.UpdateVMStatus(v.ID, string(VMStatusPreConfiguring))
		if err != nil {
			logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusPreConfiguring, "err", err)
		}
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

		err := db.UpdateVMStatus(v.ID, string(VMStatusPreDeleting))
		if err != nil {
			logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusPreDeleting, "err", err)
		}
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

		err := db.UpdateVMStatus(v.ID, string(VMStatusPreConfiguring))
		if err != nil {
			logger.Error("failed to update status of VM", "vmid", v.ID, "new_status", VMStatusPreConfiguring, "err", err)
		}
	}
}

func createInterfaces(parentCtx context.Context, vmNodes map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Creating interfaces in worker")

	interfaces, err := db.GetInterfacesWithStatus(string(InterfaceStatusPreCreating))
	if err != nil {
		logger.Error("failed to get interfaces with 'pre-creating' status", "error", err)

		return
	}

	for _, iface := range interfaces {
		dbVM, err := db.GetVMByID(uint64(iface.VMID))
		if err != nil {
			logger.Error("failed to get VM by ID for interface", "interface_id", iface.ID, "vmid", iface.VMID, "err", err)

			continue
		}

		if !slices.Contains(goodVMStatesForInterfacesManipulation, VMStatus(dbVM.Status)) {
			logger.Warn("Can't create configure interface. VM not in a good state for interface manipulation", "vmid", iface.VMID, "interface_id", iface.ID, "vm_status", dbVM.Status)

			continue
		}

		nodeName, ok := vmNodes[uint64(iface.VMID)]
		if !ok {
			logger.Error("Can't configure interface. VM not found on cluster resources", "vmid", iface.VMID, "interface_id", iface.ID)

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			logger.Error("Can't get node. Can't configure interface", "err", err, "vmid", iface.VMID, "interface_id", iface.ID)

			continue
		}

		vm, err := getProxmoxVM(parentCtx, node, int(iface.VMID))
		if err != nil {
			logger.Error("Can't get VM. Can't configure VM", "err", err, "vmid", iface.VMID)

			continue
		}

		mnets := vm.VirtualMachineConfig.Nets
		// mnets := map[net0:virtio=BC:24:11:D2:FA:F0,bridge=vmbr0,firewall=1 net1:virtio=BC:24:11:B6:1C:2A,bridge=sassoint,firewall=1]

		// To avoid increasing the netX index indefinitely, we find the first
		// empty index
		snet := make([]int, len(mnets))
		i := 0

		for k := range mnets {
			tmp := strings.TrimPrefix(k, "net")

			tmpN, err := strconv.Atoi(tmp)
			if err != nil {
				continue
			}

			snet[i] = tmpN
			i++
		}

		slices.Sort(snet)
		logger.Debug("Current network interfaces on Proxmox VM", "mnets", mnets, "snet", snet)

		firstEmptyIndex := -1

		for i := range snet {
			if snet[i] != i {
				firstEmptyIndex = i

				break
			}
		}

		if firstEmptyIndex == -1 {
			firstEmptyIndex = len(snet)
		}

		vnet, err := db.GetNetByID(iface.VNetID)
		if err != nil {
			logger.Error("failed to get net by ID", "interface_id", iface.ID, "net_id", iface.VNetID, "err", err)

			continue
		}

		v := "virtio,bridge=" + vnet.Name

		if cClone.EnableFirewall {
			v += ",firewall=1"
		}

		if cClone.MTU.Set {
			value := cClone.MTU.MTU
			if cClone.MTU.SameAsBridge {
				value = 1
			}

			v = fmt.Sprintf("%s,mtu=%d", v, value)
		}

		if iface.VlanTag != 0 {
			v = fmt.Sprintf("%s,tag=%d", v, iface.VlanTag)
		}

		o := gprox.VirtualMachineOption{
			Name:  "net" + strconv.Itoa(firstEmptyIndex),
			Value: v,
		}

		isSuccessful, err := configureVM(parentCtx, vm, o)
		if err != nil {
			logger.Error("failed to add network interface to Proxmox VM", "error", err)

			continue
		}

		if !isSuccessful {
			logger.Error("failed to add network interface to Proxmox VM")

			continue
		}

		removeCard := func() {
			toDelete := fmt.Sprintf("net%d,ipconfig%d", firstEmptyIndex, firstEmptyIndex)

			isSuccessful, err := configureVM(context.WithoutCancel(parentCtx), vm, gprox.VirtualMachineOption{Name: "delete", Value: toDelete})
			if err != nil || !isSuccessful {
				logger.Error("failed to remove network interface from Proxmox VM after failed creation", "vmid", iface.VMID, "interface_id", iface.ID, "options", toDelete, "error", err)

				return
			}

			logger.Warn("Removed network interface from Proxmox VM after failed creation", "vmid", iface.VMID, "interface_id", iface.ID, "options", toDelete)
		}

		o2 := gprox.VirtualMachineOption{
			Name:  "ipconfig" + strconv.Itoa(firstEmptyIndex),
			Value: ipConfigValue(&iface),
		}

		logger.Debug("Configuring network interface on Proxmox VM", "option", o2)

		isSuccessful, err = configureVM(parentCtx, vm, o2)
		if err != nil {
			logger.Error("failed to configure network interface on Proxmox VM", "error", err)
			removeCard()

			continue
		}

		if !isSuccessful {
			logger.Error("failed to configure network interface on Proxmox VM")
			removeCard()

			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		err = vm.RegenerateCloudInitImage(ctx)

		cancel()

		if err != nil {
			logger.Error("failed to regenerate cloud-init image on Proxmox VM", "error", err)
		}

		ok, err = db.UpdateInterfaceIfStatus(iface.ID, string(InterfaceStatusPreCreating), map[string]any{
			"local_id": firstEmptyIndex,
			"status":   string(InterfaceStatusReady),
		})
		if err != nil || !ok {
			logger.Error("failed to set interface to ready, it changed meanwhile or the update failed", "interface_id", iface.ID, "err", err)
			removeCard()

			continue
		}
	}
}

// deleteInterfaces removes the cards of interfaces in 'pre-deleting' status.
// Interfaces left in 'deleting' by a failed or interrupted task are retried:
// if their card is already gone only the row is deleted. It must run before
// createInterfaces, which could otherwise reuse the netX index of such a card.
func deleteInterfaces(parentCtx context.Context, vmNodes map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Deleting interfaces in worker")

	interfaces, err := db.GetInterfacesWithStatus(string(InterfaceStatusPreDeleting))
	if err != nil {
		logger.Error("failed to get interfaces with 'pre-deleting' status", "error", err)

		return
	}

	deleting, err := db.GetInterfacesWithStatus(string(InterfaceStatusDeleting))
	if err != nil {
		logger.Error("failed to get interfaces with 'deleting' status", "error", err)

		return
	}

	interfaces = append(interfaces, deleting...)

	for _, iface := range interfaces {
		if parentCtx.Err() != nil {
			return
		}

		nodeName, ok := vmNodes[uint64(iface.VMID)]
		if !ok {
			logger.Error("Can't delete interface. VM not found on cluster resources", "vmid", iface.VMID, "interface_id", iface.ID)

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			logger.Error("Can't get node. Can't delete interface", "err", err, "vmid", iface.VMID, "interface_id", iface.ID)

			continue
		}

		vm, err := getProxmoxVM(parentCtx, node, int(iface.VMID))
		if err != nil {
			logger.Error("Can't get VM. Can't delete interface", "err", err, "vmid", iface.VMID, "interface_id", iface.ID)

			continue
		}

		if _, ok := vm.VirtualMachineConfig.Nets[fmt.Sprintf("net%d", iface.LocalID)]; ok {
			ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
			t, err := vm.Config(ctx, gprox.VirtualMachineOption{
				Name:  "delete",
				Value: fmt.Sprintf("net%d,ipconfig%d", iface.LocalID, iface.LocalID),
			})

			cancel()

			if err != nil {
				logger.Error("failed to remove network interface from Proxmox VM", "interface_id", iface.ID, "vmid", iface.VMID, "error", err)

				continue
			}

			err = db.UpdateInterfaceStatus(iface.ID, string(InterfaceStatusDeleting))
			if err != nil {
				logger.Error("failed to update interface status to deleting", "interface", iface, "err", err)
			}

			isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, t)
			if err != nil || !isSuccessful {
				logger.Error("failed to remove network interface from Proxmox VM, retrying in the next cycle", "interface_id", iface.ID, "vmid", iface.VMID, "error", err)

				continue
			}
		}

		err = db.DeleteInterfaceByID(iface.ID)
		if err != nil {
			logger.Error("failed to delete interface from DB", "interface", iface, "err", err)
		}
	}
}

func configureInterfaces(parentCtx context.Context, vmNodes map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Configuring interfaces in worker")

	interfaces, err := db.GetInterfacesWithStatus(string(InterfaceStatusPreConfiguring))
	if err != nil {
		logger.Error("failed to get interfaces with 'pre-creating' status", "error", err)

		return
	}

	for _, iface := range interfaces {
		if parentCtx.Err() != nil {
			return
		}

		dbVM, err := db.GetVMByID(uint64(iface.VMID))
		if err != nil {
			logger.Error("failed to get VM by ID for interface", "interface_id", iface.ID, "vmid", iface.VMID, "err", err)

			continue
		}

		if !slices.Contains(goodVMStatesForInterfacesManipulation, VMStatus(dbVM.Status)) {
			logger.Warn("Can't configure interface. VM not in a good state for interface manipulation", "vmid", iface.VMID, "interface_id", iface.ID, "vm_status", dbVM.Status)

			continue
		}

		dbNet, err := db.GetNetByID(iface.VNetID)
		if err != nil {
			logger.Error("failed to get net by ID", "interface_id", iface.ID, "net_id", iface.VNetID, "err", err)

			continue
		}

		nodeName, ok := vmNodes[uint64(iface.VMID)]
		if !ok {
			logger.Error("Can't configure interface. VM not found on cluster resources", "vmid", iface.VMID, "interface_id", iface.ID)

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			logger.Error("Can't get node. Can't configure interface", "err", err, "vmid", iface.VMID, "interface_id", iface.ID)

			continue
		}

		vm, err := getProxmoxVM(parentCtx, node, int(iface.VMID))
		if err != nil {
			logger.Error("Can't get VM. Can't configure VM", "err", err, "vmid", iface.VMID)

			continue
		}

		s := fmt.Sprintf("net%d", iface.LocalID)

		pnet, ok := vm.VirtualMachineConfig.Nets[s]
		if !ok {
			logger.Error("Can't configure interface. Network not found on Proxmox VM, setting status to unknown", "interface_id", iface.ID, "vmid", iface.VMID, "local_id", iface.LocalID)

			_, err = db.UpdateInterfaceIfStatus(iface.ID, string(InterfaceStatusPreConfiguring), map[string]any{"status": string(InterfaceStatusUnknown)})
			if err != nil {
				logger.Error("failed to update interface status to unknown", "interface_id", iface.ID, "err", err)
			}

			continue
		}

		ok, err = db.UpdateInterfaceIfStatus(iface.ID, string(InterfaceStatusPreConfiguring), map[string]any{"status": string(InterfaceStatusConfiguring)})
		if err != nil || !ok {
			logger.Error("failed to update interface status to configuring", "interface", iface, "err", err)

			continue
		}

		pnet = updateBridgeIfDifferent(pnet, dbNet.Name)

		if dbNet.VlanAware {
			pnet = substituteVlanTag(pnet, iface.VlanTag)
		}

		isSuccessful, err := configureVM(parentCtx, vm, gprox.VirtualMachineOption{Name: s, Value: pnet})
		if err != nil || !isSuccessful {
			logger.Error("failed to update network interface on Proxmox VM, retrying in the next cycle", "interface_id", iface.ID, "vmid", iface.VMID, "error", err)
			requeueInterfaceConfiguration(iface.ID)

			continue
		}

		isSuccessful, err = configureVM(parentCtx, vm, gprox.VirtualMachineOption{Name: fmt.Sprintf("ipconfig%d", iface.LocalID), Value: ipConfigValue(&iface)})
		if err != nil || !isSuccessful {
			logger.Error("failed to configure ip of network interface on Proxmox VM, retrying in the next cycle", "interface_id", iface.ID, "vmid", iface.VMID, "error", err)
			requeueInterfaceConfiguration(iface.ID)

			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		err = vm.RegenerateCloudInitImage(ctx)

		cancel()

		if err != nil {
			logger.Error("failed to regenerate cloud-init image on Proxmox VM", "error", err)
		}

		_, err = db.UpdateInterfaceIfStatus(iface.ID, string(InterfaceStatusConfiguring), map[string]any{"status": string(InterfaceStatusReady)})
		if err != nil {
			logger.Error("failed to update interface status to ready", "interface", iface, "err", err)

			continue
		}
	}
}

func requeueInterfaceConfiguration(id uint) {
	_, err := db.UpdateInterfaceIfStatus(id, string(InterfaceStatusConfiguring), map[string]any{"status": string(InterfaceStatusPreConfiguring)})
	if err != nil {
		logger.Error("failed to update interface status to pre-configuring", "interface_id", id, "err", err)
	}
}

func deleteBackups(parentCtx context.Context, mapVMContent map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Deleting backups in worker")

	bkr, err := db.GetBackupRequestWithStatusAndType(BackupRequestStatusPending, BackupRequestTypeDelete)
	if err != nil {
		logger.Error("failed to get backup requests", "status", BackupRequestStatusPending, "type", BackupRequestTypeDelete, "error", err)

		return
	}

	for _, r := range bkr {
		if parentCtx.Err() != nil {
			return
		}

		if time.Since(r.CreatedAt) > backupRequestMaxAge {
			logger.Error("Can't delete backup. Request is too old", "id", r.ID, "vmid", r.VMID, "created_at", r.CreatedAt)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		slog.Debug("Deleting backup", "id", r.ID)

		if r.Volid == nil {
			slog.Error("Can't delete backup. Volid is nil", "id", r.ID)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		nodeName, ok := mapVMContent[uint64(r.VMID)]
		if !ok {
			logger.Error("Can't delete backup. Not found on cluster resources", "vmid", r.VMID)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			logger.Error("failed to get Proxmox node", "node", nodeName, "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		storage, err := getProxmoxStorage(parentCtx, node, cBackup.Storage)
		if err != nil {
			logger.Error("failed to get Proxmox storage", "storage", cBackup.Storage, "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		t, err := storage.DeleteContent(ctx, *r.Volid)

		cancel()

		if err != nil {
			logger.Error("failed to delete content", "error", err)

			// The request fails only if the backup is known to be gone,
			// otherwise the error is considered transient.
			backups, err := getProxmoxStorageBackups(parentCtx, storage, r.VMID)
			if err == nil && !slices.ContainsFunc(backups, func(b *gprox.StorageContent) bool { return b.Volid == *r.Volid }) {
				logger.Error("Can't delete backup. Volid not found on storage", "id", r.ID, "volid", *r.Volid)

				err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
				if err != nil {
					logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
				}

				continue
			}

			countBackupRequestAttempt(r.ID)

			continue
		}

		isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, t)
		if err != nil {
			logger.Error("failed to wait for Proxmox task completion", "error", err)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		var status string
		if isSuccessful {
			status = BackupRequestStatusCompleted
		} else {
			status = BackupRequestStatusFailed
		}

		err = db.UpdateBackupRequestStatus(r.ID, status)
		if err != nil {
			logger.Error("failed to update backup request status", "status", status, "id", r.ID, "error", err)
		}
	}
}

func countBackupRequestAttempt(id uint) {
	err := db.CountBackupRequestAttempt(id, backupRequestMaxAttempts)
	if err != nil {
		logger.Error("failed to count backup request attempt", "id", id, "error", err)
	}
}

func restoreBackups(parentCtx context.Context, mapVMContent map[uint64]string) { //nolint:maintidx
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Restoring backups in worker")

	bkr, err := db.GetBackupRequestWithStatusAndType(BackupRequestStatusPending, BackupRequestTypeRestore)
	if err != nil {
		logger.Error("failed to get backup requests", "status", BackupRequestStatusPending, "type", BackupRequestTypeRestore, "error", err)

		return
	}

	for _, r := range bkr {
		if parentCtx.Err() != nil {
			return
		}

		if time.Since(r.CreatedAt) > backupRequestMaxAge {
			logger.Error("Can't restore backup. Request is too old", "id", r.ID, "vmid", r.VMID, "created_at", r.CreatedAt)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		slog.Debug("Restoring backup", "id", r.ID)

		if r.Volid == nil {
			slog.Error("Can't restore backup. Volid is nil", "id", r.ID)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		nodeName, ok := mapVMContent[uint64(r.VMID)]
		if !ok {
			logger.Error("Can't restore backup. Not found on cluster resources", "vmid", r.VMID)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			logger.Error("failed to get Proxmox node", "node", nodeName, "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		// The restore replaces the whole VM configuration with the one in the
		// backup. Cores and RAM are forced to the values in the DB, which is
		// authoritative for the resource limits, and the description to the
		// marker, which older backups may lack.
		v, err := db.GetVMByID(uint64(r.VMID))
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				logger.Error("Can't restore backup. VM not found in DB", "id", r.ID, "vmid", r.VMID)

				err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
				if err != nil {
					logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
				}

				continue
			}

			logger.Error("failed to get VM from DB", "id", r.ID, "vmid", r.VMID, "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		if v.Status != string(VMStatusStopped) || v.CreatedAt.After(r.CreatedAt) {
			logger.Error("Can't restore backup. VM is not stopped or was created after the request", "id", r.ID, "vmid", r.VMID, "status", v.Status)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		// The restore recreates the disk at the size it had at backup time.
		// This is the authoritative check: another restore of the same VM may
		// have lowered the disk in the DB after the request was accepted.
		// Any error fails the request instead of leaving it pending, as a
		// pending restore blocks start and stop of the VM.
		bkConfig, err := getProxmoxBackupConfig(parentCtx, node, *r.Volid)
		if err != nil {
			logger.Error("Can't restore backup. Backup disk size unknown", "id", r.ID, "vmid", r.VMID, "error", err)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		bkDisk, err := getSizeFromStorageString(bkConfig.SCSI0)
		if err != nil {
			logger.Error("Can't restore backup. Backup disk size unknown", "id", r.ID, "vmid", r.VMID, "error", err)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		if bkDisk > v.Disk {
			logger.Error("Can't restore backup. Backup disk is larger than VM disk", "id", r.ID, "vmid", r.VMID, "backup_disk", bkDisk, "vm_disk", v.Disk)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		options := []gprox.VirtualMachineOption{
			{Name: "force", Value: "1"},
			{Name: "archive", Value: r.Volid},
			{Name: "cores", Value: v.Cores},
			{Name: "memory", Value: v.RAM},
			{Name: "description", Value: vmMarker(v)},
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		t, err := node.NewVirtualMachine(ctx, int(r.VMID), options...)

		cancel()

		if err != nil {
			logger.Error("failed to create new vm", "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, t)
		if err != nil && parentCtx.Err() != nil {
			// The server is shutting down. The request stays pending, so the
			// restore is performed again at the next start.
			logger.Warn("Restore interrupted by shutdown, leaving request pending", "id", r.ID, "vmid", r.VMID, "error", err)

			return
		}

		if err != nil || !isSuccessful {
			logger.Error("failed to restore backup", "id", r.ID, "vmid", r.VMID, "error", err)

			err = reconcileVMAfterRestore(parentCtx, node, uint64(r.VMID), restoreFailed)
			if errors.Is(err, errRestoredNetsNotReconciled) {
				logger.Error("failed to reconcile network cards after failed restore, leaving request pending", "id", r.ID, "vmid", r.VMID, "error", err)

				continue
			}

			if err != nil {
				logger.Error("failed to reconcile VM after failed restore", "id", r.ID, "vmid", r.VMID, "error", err)
			}

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		// The reconciliation must happen before the request is marked as
		// completed: a VM with a pending restore request can't be started.
		err = reconcileVMAfterRestore(parentCtx, node, uint64(r.VMID), restoreSucceeded)
		if errors.Is(err, errRestoredNetsNotReconciled) {
			logger.Error("failed to reconcile network cards after restore, leaving request pending", "id", r.ID, "vmid", r.VMID, "error", err)

			continue
		}

		if err != nil {
			logger.Error("failed to reconcile VM after restore, setting it to pre-configuring", "id", r.ID, "vmid", r.VMID, "error", err)

			err = db.UpdateVMStatus(uint64(r.VMID), string(VMStatusPreConfiguring))
			if err != nil {
				logger.Error("failed to set VM to pre-configuring", "vmid", r.VMID, "error", err)
			}
		}

		err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusCompleted)
		if err != nil {
			logger.Error("failed to update backup request status", "status", BackupRequestStatusCompleted, "id", r.ID, "error", err)
		}
	}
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

	realCores := vm.VirtualMachineConfig.Cores
	realRAM := uint(vm.VirtualMachineConfig.Memory)

	succeeded := outcome == restoreSucceeded
	exceeds := realCores > int(v.Cores) || realRAM > v.RAM
	differs := realCores != int(v.Cores) || realRAM != v.RAM

	// After a failed restore the VM may have no disk: configureVMs can't
	// complete such a VM, so it is set to 'pre-configuring' only when it has
	// more resources than allowed.
	if exceeds || (succeeded && differs) {
		logger.Warn("VM resources differ from DB after restore", "vmid", vmID, "cores", realCores, "db_cores", v.Cores, "ram", realRAM, "db_ram", v.RAM, "restore_succeeded", succeeded)

		err = db.UpdateVMStatus(vmID, string(VMStatusPreConfiguring))
		if err != nil {
			return fmt.Errorf("failed to set VM %d to pre-configuring: %w", vmID, err)
		}
	}

	return reconcileRestoredDisk(vm, v, outcome)
}

// reconcileRestoredNets keeps only the cards that match a ready interface row
func reconcileRestoredNets(parentCtx context.Context, vm *gprox.VirtualMachine, vmID uint64) error {
	ifaces, err := db.GetInterfacesByVMID(vmID)
	if err != nil {
		return fmt.Errorf("failed to get interfaces of VM %d: %w", vmID, err)
	}

	netNames := make(map[uint]string)

	for _, iface := range ifaces {
		if _, ok := netNames[iface.VNetID]; ok {
			continue
		}

		n, err := db.GetNetByID(iface.VNetID)
		if err != nil {
			return fmt.Errorf("failed to get net %d: %w", iface.VNetID, err)
		}

		netNames[iface.VNetID] = n.Name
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

		isSuccessful, err := configureVM(parentCtx, vm, gprox.VirtualMachineOption{Name: "delete", Value: strings.Join(toDelete, ",")})
		if err != nil {
			return fmt.Errorf("failed to remove network cards of VM %d: %w", vmID, err)
		}

		if !isSuccessful {
			return fmt.Errorf("failed to remove network cards of VM %d", vmID)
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

func createBackups(parentCtx context.Context, mapVMContent map[uint64]string) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Creating backups in worker")

	bkr, err := db.GetBackupRequestWithStatusAndType(BackupRequestStatusPending, BackupRequestTypeCreate)
	if err != nil {
		logger.Error("failed to get backup requests", "status", BackupRequestStatusPending, "type", BackupRequestTypeCreate, "error", err)

		return
	}

	for _, r := range bkr {
		if parentCtx.Err() != nil {
			return
		}

		if time.Since(r.CreatedAt) > backupRequestMaxAge {
			logger.Error("Can't create backup. Request is too old", "id", r.ID, "vmid", r.VMID, "created_at", r.CreatedAt)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		slog.Debug("Creating backup", "id", r.ID)

		nodeName, ok := mapVMContent[uint64(r.VMID)]
		if !ok {
			logger.Error("Can't create backup. Not found on cluster resources", "vmid", r.VMID)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			logger.Error("failed to get Proxmox node", "node", nodeName, "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		notes, err := generateBackNotes(r.Name, r.Notes, r.OwnerID, r.OwnerType)
		if err != nil {
			logger.Error("failed to generate backup notes", "error", err)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		t, err := node.Vzdump(ctx, &gprox.VirtualMachineBackupOptions{
			Storage:       cBackup.Storage,
			VMID:          uint64(r.VMID),
			Mode:          "snapshot",
			Remove:        false,
			Compress:      "zstd",
			NotesTemplate: notes,
		})

		cancel()

		if err != nil {
			slog.Error("failed to create vzdump", "error", err)
			countBackupRequestAttempt(r.ID)

			continue
		}

		isSuccessful, err := waitForProxmoxTaskCompletion(parentCtx, t)
		if err != nil {
			logger.Error("failed to wait for Proxmox task completion", "error", err)

			err = db.UpdateBackupRequestStatus(r.ID, BackupRequestStatusFailed)
			if err != nil {
				logger.Error("failed to update backup request status to failed", "id", r.ID, "error", err)
			}

			continue
		}

		var status string
		if isSuccessful {
			status = BackupRequestStatusCompleted
		} else {
			status = BackupRequestStatusFailed
		}

		err = db.UpdateBackupRequestStatus(r.ID, status)
		if err != nil {
			logger.Error("failed to update backup request status", "status", status, "id", r.ID, "error", err)
		}
	}
}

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

	for _, v := range vms {
		nodeName, ok := vmNodes[v.ID]
		if !ok {
			logger.Error("Can't configure VM. Not found on cluster resources", "vmid", v.ID)

			continue
		}

		node, err := getProxmoxNode(parentCtx, client, nodeName)
		if err != nil {
			continue
		}

		vm, err := getProxmoxVM(parentCtx, node, int(v.ID))
		if err != nil {
			continue
		}

		var sshKeys []db.SSHKey
		if v.OwnerType == "Group" {
			sshKeys, err = db.GetSSHKeysByGroupID(v.OwnerID)
		} else {
			sshKeys, err = db.GetSSHKeysByUserID(v.OwnerID)
		}

		if err != nil {
			logger.Error("failed to get SSH keys for user", "vmid", v.ID, "ownerID", v.OwnerID, "ownerType", v.OwnerType, "err", err)

			continue
		}

		if v.IncludeGlobalSSHKeys {
			globalKeys, err := db.GetGlobalSSHKeys()
			if err != nil {
				logger.Error("failed to get global SSH keys", "vmid", v.ID, "err ", err)

				continue
			}

			sshKeys = append(sshKeys, globalKeys...)
		}

		var keys strings.Builder
		for i := range sshKeys {
			_, _ = keys.WriteString(sshKeys[i].Key + "\n")
		}

		cloudInitKeys := strings.ReplaceAll(url.QueryEscape(keys.String()), "+", "%20")

		if vm.VirtualMachineConfig.SSHKeys == cloudInitKeys {
			continue
		}

		sshOption := gprox.VirtualMachineOption{
			Name:  "sshkeys",
			Value: cloudInitKeys,
		}
		if cloudInitKeys == "" {
			sshOption = gprox.VirtualMachineOption{Name: "delete", Value: "sshkeys"}
		}

		isSuccessful, err := configureVM(parentCtx, vm, sshOption)
		if err != nil {
			logger.Error("failed to set ssh keys on VM", "vmid", v.ID, "err", err)

			continue
		}

		logger.Debug("Task finished", "isSuccessful", isSuccessful)

		if !isSuccessful {
			logger.Error("failed to set ssh keys on VM", "vmid", v.ID)

			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		err = vm.RegenerateCloudInitImage(ctx)

		cancel()

		if err != nil {
			logger.Error("failed to regenerate cloud init image on VM", "vmid", v.ID, "err", err)
		}

		if v.OwnerType == "Group" && lastConfigureSSHKeysTime.After(v.CreatedAt) {
			err = notify.SendSSHKeysChangedOnVMToGroup(v.OwnerID, v.Name)
			if err != nil {
				logger.Error("failed to send SSH keys changed notification to group", "vmid", v.ID, "err", err)
			}
		}
	}

	lastConfigureSSHKeysTime = time.Now()
}

func enforceVMLifetimes(parentCtx context.Context) {
	if parentCtx.Err() != nil {
		return
	}

	t := time.Now().AddDate(0, 3, 0) // 3 months from now

	vms, err := db.GetVMsWithLifetimesLessThanAndStatusIN(t, []string{
		string(VMStatusRunning),
		string(VMStatusStopped),
		string(VMStatusPaused),
	})
	if err != nil {
		logger.Error("failed to get VMs with lifetimes less than", "time", t, "error", err)

		return
	}

	fn := func(n int64) func(not db.VMExpirationNotification) bool {
		return func(not db.VMExpirationNotification) bool {
			return int64(not.DaysBefore) == n
		}
	}

	for _, v := range vms {
		notifications, err := db.GetVMExpirationNotifications(v.ID, v.LifeTime)
		if err != nil {
			logger.Error("failed to get VM expiration notifications for VM", "vmid", v.ID, "error", err)

			continue
		}

		switch {
		case v.LifeTime.Before(time.Now().Add(-7 * 24 * time.Hour)):
			// The VM expired more than 7 days ago, we delete it
			updated, err := db.UpdateVMStatusIfLifeTime(v.ID, v.LifeTime, string(VMStatusPreDeleting))
			if err != nil {
				logger.Error("failed to delete expired VM", "vmid", v.ID, "error", err)

				continue
			}

			if !updated {
				continue
			}

			if v.OwnerType == "Group" {
				err = notify.SendVMEliminatedNotificationToGroup(v.OwnerID, v.Name)
			} else {
				err = notify.SendVMEliminatedNotification(v.OwnerID, v.Name)
			}

			if err != nil {
				logger.Error("failed to send VM eliminated notification", "vmid", v.ID, "error", err)
			}
		case v.LifeTime.Before(time.Now()) && !slices.ContainsFunc(notifications, fn(0)):
			if v.Status == string(VMStatusStopped) {
				if v.OwnerType == "Group" {
					err = notify.SendLifetimeOfVMExpiredToGroup(v.OwnerID, v.Name)
				} else {
					err = notify.SendLifetimeOfVMExpired(v.OwnerID, v.Name)
				}

				if err != nil {
					logger.Error("failed to send VM stopped notification", "vmid", v.ID, "error", err)
				}

				// We use the 0 days_before to indicate that the VM has expired
				_, err = db.NewVMExpirationNotification(v.ID, 0, v.LifeTime)
				if err != nil {
					logger.Error("failed to create VM expiration notification", "vmid", v.ID, "days_before", 0, "error", err)
				}

				continue
			}

			lastTimeFailed, exists := vmFailedChangeStatus[v.ID]
			if exists && lastTimeFailed.After(time.Now().Add(-time.Hour)) {
				// We failed to stop the VM less than an hour ago, we skip it
				continue
			}

			// The VM expired, but less than 7 days ago, we send the last notification
			// and stop the VM if it is running
			if v.Status != string(VMStatusStopped) {
				current, err := db.GetVMByID(v.ID)
				if err != nil || !current.LifeTime.Equal(v.LifeTime) {
					continue
				}

				err = changeVMStatusBypass(parentCtx, v.ID, "stop")
				if err != nil {
					vmFailedChangeStatus[v.ID] = time.Now()
					logger.Error("failed to stop expired VM", "vmid", v.ID, "error", err)

					continue
				}
			}

			if v.OwnerType == "Group" {
				err = notify.SendVMStoppedNotificationToGroup(v.OwnerID, v.Name)
			} else {
				err = notify.SendVMStoppedNotification(v.OwnerID, v.Name)
			}

			if err != nil {
				logger.Error("failed to send VM stopped notification", "vmid", v.ID, "error", err)
			}

			// We use the 0 days_before to indicate that the VM has expired
			_, err = db.NewVMExpirationNotification(v.ID, 0, v.LifeTime)
			if err != nil {
				logger.Error("failed to create VM expiration notification", "vmid", v.ID, "days_before", 0, "error", err)
			}
		default:
			for _, i := range []int64{1, 2, 4, 7, 15, 30, 60, 90} {
				if slices.ContainsFunc(notifications, fn(i)) {
					break
				}

				if v.LifeTime.Before(time.Now().AddDate(0, 0, int(i))) && v.LifeTime.After(v.CreatedAt.AddDate(0, 0, int(i))) {
					// Send notification for i day before expiration
					if v.OwnerType == "Group" {
						err = notify.SendVMExpirationNotificationToGroup(v.OwnerID, v.Name, int(i))
					} else {
						err = notify.SendVMExpirationNotification(v.OwnerID, v.Name, int(i))
					}

					if err != nil {
						logger.Error("failed to send VM expiration notification", "vmid", v.ID, "days_before", i, "error", err)

						continue
					}

					_, err = db.NewVMExpirationNotification(v.ID, uint(i), v.LifeTime)
					if err != nil {
						logger.Error("failed to create VM expiration notification", "vmid", v.ID, "days_before", i, "error", err)
					}

					break
				}
			}
		}
	}
}

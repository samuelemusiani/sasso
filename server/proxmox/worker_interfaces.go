package proxmox

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	gprox "github.com/luthermonson/go-proxmox"
	"samuelemusiani/sasso/server/db"
)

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

		vm, err := resolveVM(parentCtx, vmNodes, uint64(iface.VMID))
		if err != nil {
			logger.Error("Can't create interface", "vmid", iface.VMID, "interface_id", iface.ID, "err", err)

			continue
		}

		// The first free index keeps the netX index from growing indefinitely
		firstEmptyIndex := firstFreeNetIndex(vm.VirtualMachineConfig.Nets)
		logger.Debug("Current network interfaces on Proxmox VM", "nets", vm.VirtualMachineConfig.Nets, "free_index", firstEmptyIndex)

		vnet, err := db.GetNetByID(iface.VNetID)
		if err != nil {
			logger.Error("failed to get net by ID", "interface_id", iface.ID, "net_id", iface.VNetID, "err", err)

			continue
		}

		o := gprox.VirtualMachineOption{
			Name:  "net" + strconv.Itoa(firstEmptyIndex),
			Value: netOptionValue(vnet, &iface),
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

		updated, err := db.UpdateInterfaceIfStatus(iface.ID, string(InterfaceStatusPreCreating), map[string]any{
			"local_id": firstEmptyIndex,
			"status":   string(InterfaceStatusReady),
		})
		if err != nil || !updated {
			logger.Error("failed to set interface to ready, it changed meanwhile or the update failed", "interface_id", iface.ID, "err", err)
			removeCard()

			continue
		}
	}
}

func firstFreeNetIndex(nets map[string]string) int {
	for i := 0; ; i++ {
		if _, ok := nets["net"+strconv.Itoa(i)]; !ok {
			return i
		}
	}
}

func netOptionValue(vnet *db.Net, iface *db.Interface) string {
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

	return v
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

		vm, err := resolveVM(parentCtx, vmNodes, uint64(iface.VMID))
		if err != nil {
			logger.Error("Can't delete interface", "vmid", iface.VMID, "interface_id", iface.ID, "err", err)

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

		vm, err := resolveVM(parentCtx, vmNodes, uint64(iface.VMID))
		if err != nil {
			logger.Error("Can't configure interface", "vmid", iface.VMID, "interface_id", iface.ID, "err", err)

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

package proxmox

import (
	"context"
	"strings"
	"time"

	gprox "github.com/luthermonson/go-proxmox"
	"samuelemusiani/sasso/server/db"
)

func setDBVNetStatus(v *db.Net, s VMStatus) {
	err := db.UpdateVNetStatus(v.ID, string(s))
	if err != nil {
		logger.Error("failed to update status of VNet", "vnet", v.Name, "new_status", s, "err", err)
	}
}

func setDBVNetsStatus(vnets []db.Net, s VMStatus) {
	for i := range vnets {
		setDBVNetStatus(&vnets[i], s)
	}
}

// applySDN applies the pending SDN changes in Proxmox and reports whether they
// were applied. If the apply task fails, the VNets in changed are set to
// unknown.
func applySDN(parentCtx context.Context, cluster *gprox.Cluster, changed []db.Net) bool {
	isSuccessful, err := runTask(parentCtx, cluster.SDNApply)
	if err != nil {
		logger.Error("failed to apply SDN changes in Proxmox", "error", err)

		return false
	}

	if !isSuccessful {
		logger.Error("failed to apply SDN changes in Proxmox")
		setDBVNetsStatus(changed, VNetStatusUnknown)

		return false
	}

	logger.Debug("SDN changes applied successfully")

	return true
}

func createVNets(parentCtx context.Context, cluster *gprox.Cluster) {
	if parentCtx.Err() != nil {
		return
	}

	logger.Debug("Creating VNets in worker")

	vnets, err := db.GetVNetsWithStatus(string(VNetStatusPreCreating))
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

		setDBVNetStatus(&v, VNetStatusCreating)
	}

	if len(created) == 0 {
		return
	}

	if applySDN(parentCtx, cluster, created) {
		setDBVNetsStatus(created, VNetStatusReady)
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

		setDBVNetStatus(&v, VNetStatusDeleting)
	}

	if len(deleted) == 0 {
		return
	}

	if !applySDN(parentCtx, cluster, deleted) {
		return
	}

	for _, v := range deleted {
		err = db.DeleteNetByID(v.ID)
		if err != nil {
			logger.Error("failed to delete VNet from DB", "vnet", v.Name, "err", err)
		}
	}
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

	if applySDN(parentCtx, cluster, updated) {
		setDBVNetsStatus(updated, VNetStatusReady)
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

			setDBVNetStatus(&v, VNetStatusUnknown)

			continue
		}

		if pvn.Tag != v.Tag {
			logger.Warn("VNet tag mismatch. Setting status to unknown", "vnet", v.Name, "db_tag", v.Tag, "proxmox_tag", pvn.Tag)

			setDBVNetStatus(&v, VNetStatusUnknown)

			continue
		}

		intToBool := func(i int) bool {
			return i == 1
		}

		if v.VlanAware != intToBool(pvn.VlanAware) {
			logger.Warn("VNet vlan_aware mismatch. Setting status to unknown", "vnet", v.Name, "db_vlan_aware", v.VlanAware, "proxmox_vlan_aware", intToBool(pvn.VlanAware))

			setDBVNetStatus(&v, VNetStatusUnknown)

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

			setDBVNetStatus(&v, VNetStatusPreCreating)

			continue
		}

		// Empty state means that the VNet is created and applied
		if pvn.Name != v.Name || pvn.Tag != v.Tag || pvn.State != "" {
			logger.Warn("VNet in 'creating' status found in Proxmox. But it has different configuration. Setting status to unknown", "vnet", v.Name, "db_name", v.Name, "proxmox_name", pvn.Name, "db_tag", v.Tag, "proxmox_tag", pvn.Tag)

			setDBVNetStatus(&v, VNetStatusUnknown)

			continue
		}

		logger.Info("VNet in 'creating' status found in Proxmox with correct configuration. Setting status to ready", "vnet", v.Name)

		setDBVNetStatus(&v, VNetStatusReady)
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

			setDBVNetStatus(&v, VNetStatusUnknown)

			continue
		}

		logger.Warn("VNet in 'deleting' status found in Proxmox. Setting status to pre-deleting to trigger deletion", "vnet", v.Name)

		setDBVNetStatus(&v, VNetStatusPreDeleting)
	}
}

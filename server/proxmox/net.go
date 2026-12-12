package proxmox

import (
	"context"
	"errors"
	"slices"
	"time"

	"samuelemusiani/sasso/server/db"
)

var (
	VNetStatusUnknown       VMStatus = "unknown"
	VNetStatusReady         VMStatus = "ready"
	VNetStatusReconfiguring VMStatus = "reconfiguring"

	// The pre-status is before the main worker has acknowledged the creation or
	// deletion
	VNetStatusPreCreating VMStatus = "pre-creating"
	VNetStatusPreDeleting VMStatus = "pre-deleting"

	// This status is then the main worker has taken an action, but the vm
	// is not yet fully cloned or deleted.
	VNetStatusCreating VMStatus = "creating"
	VNetStatusDeleting VMStatus = "deleting"

	ErrVNetNotFound            = errors.New("VNet not found")
	ErrVNetHasActiveInterfaces = errors.New("VNet has active interfaces")
	ErrVNetNotReady            = errors.New("VNet is not ready")
	ErrVNetNameExists          = errors.New("VNet name already exists")
	ErrVNetHasTaggedInterfaces = errors.New("VNet has tagged interfaces")
	ErrNoSubnetAvailable       = errors.New("no subnet available")

	AllNetStates = []VMStatus{
		VNetStatusUnknown,
		VNetStatusReady,
		VNetStatusReconfiguring,
		VNetStatusPreCreating,
		VNetStatusPreDeleting,
		VNetStatusCreating,
		VNetStatusDeleting,
	}
)

func TestEndpointNetZone(parentCtx context.Context) {
	select {
	case <-time.After(5 * time.Second):
	case <-parentCtx.Done():
		return
	}

	wasError := false
	first := true

	for {
		timeToWait := 10 * time.Second
		if !isProxmoxReachable {
			timeToWait *= 2
		}

		select {
		case <-time.After(timeToWait):
		case <-parentCtx.Done():
			return
		}

		if !isProxmoxReachable {
			continue
		}

		cluster, err := getProxmoxCluster(parentCtx, client)
		if err != nil {
			logger.Error("Failed to get Proxmox cluster", "error", err)

			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
		zone, err := cluster.SDNZone(ctx, cNetwork.SDNZone)

		cancel()

		if err != nil {
			logger.Error("Failed to get Proxmox SDN cluster zone", "error", err)

			wasError = true

			continue
		}

		if zone.Name != cNetwork.SDNZone {
			logger.Error("Proxmox SDN cluster zone name mismatch", "expected", cNetwork.SDNZone, "got", zone.Name)

			wasError = true

			continue
		}

		if zone.Type != "vxlan" {
			logger.Error("Proxmox SDN cluster zone type mismatch", "expected", "vxlan", "got", zone.Type)

			wasError = true

			continue
		}

		if first {
			logger.Info("Proxmox SDN cluster zone is valid", "name", zone.Name, "type", zone.Type)

			first = false
		} else if wasError {
			logger.Info("Proxmox SDN cluster zone is valid again after error", "name", zone.Name, "type", zone.Type)

			wasError = false
		}
	}
}

// CreateNewNet only creates a network in the database.
func CreateNewNet(userID uint, name string, vlanaware bool, groupID *uint) (*db.Net, error) {
	user, err := db.GetUserByID(userID)
	if err != nil {
		logger.Error("Failed to get user by ID", "userID", userID, "error", err)

		return nil, err
	}

	// It's a net group
	if groupID != nil {
		role, err := db.GetUserRoleInGroup(userID, *groupID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, ErrNotFound
			}

			logger.Error("Failed to get user role in group", "userID", userID, "groupID", *groupID, "error", err)

			return nil, err
		}

		if role != "admin" && role != "owner" {
			return nil, ErrPermissionDenied
		}
	}

	var nets []db.Net

	// The limit of a group is checked by db.CreateNetForGroup, together with
	// the creation
	if groupID != nil {
		nets, err = db.GetNetsByGroupID(*groupID)
		if err != nil {
			logger.Error("Failed to get nets by group ID", "groupID", *groupID, "error", err)

			return nil, err
		}
	} else {
		nets, err = db.GetNetsByUserID(userID)
		if err != nil {
			logger.Error("Failed to get nets by user ID", "userID", userID, "error", err)

			return nil, err
		}

		if len(nets) >= int(user.MaxNets) {
			return nil, ErrInsufficientResources
		}
	}

	l := logger
	if groupID != nil {
		l = logger.With("groupID", *groupID)
	}

	if slices.IndexFunc(nets, func(n db.Net) bool { return n.Alias == name }) != -1 {
		l.Error("Network name already exists for user or group", "userID", userID, "name", name)

		return nil, ErrVNetNameExists
	}

	tag, err := db.GetRandomAvailableTagByZone(cNetwork.SDNZone, cNetwork.VXLANIDStart, cNetwork.VXLANIDEnd)
	if err != nil {
		logger.Error("Failed to get available tag for creating network", "userID", userID, "error", err)

		return nil, err
	}

	if tag < cNetwork.VXLANIDStart || tag > cNetwork.VXLANIDEnd {
		logger.Error("tag is out of range", "userID", userID, "tag", tag)

		return nil, errors.New("tag is out of range")
	}

	netName := cNetwork.SDNZone[0:3] + EncodeBase62(tag)

	var net *db.Net
	if groupID != nil {
		net, err = db.CreateNetForGroup(*groupID, netName, name, cNetwork.SDNZone, tag, vlanaware, string(VNetStatusPreCreating))

		switch {
		case errors.Is(err, db.ErrInsufficientResources):
			return nil, ErrInsufficientResources
		case errors.Is(err, db.ErrNotFound):
			return nil, ErrNotFound
		case errors.Is(err, db.ErrNoSubnetAvailable):
			logger.Error("No subnet available for creating network for group", "groupID", *groupID)

			return nil, ErrNoSubnetAvailable
		case err != nil:
			logger.Error("Failed to create network for group", "groupID", *groupID, "error", err)

			return nil, err
		}
	} else {
		net, err = db.CreateNetForUser(userID, netName, name, cNetwork.SDNZone, tag, vlanaware, string(VNetStatusPreCreating))

		switch {
		case errors.Is(err, db.ErrNoSubnetAvailable):
			logger.Error("No subnet available for creating network for user", "userID", userID)

			return nil, ErrNoSubnetAvailable
		case err != nil:
			logger.Error("Failed to create network for user", "userID", userID, "error", err)

			return nil, err
		}
	}

	return net, nil
}

func DeleteNet(userID uint, netID uint) error {
	net, err := db.GetNetByID(netID)
	if err != nil {
		logger.Error("Failed to get net by ID", "userID", userID, "netID", netID, "error", err)

		return ErrVNetNotFound
	}

	switch net.OwnerType {
	case "User":
		if net.OwnerID != userID {
			return ErrVNetNotFound
		}
	case "Group":
		role, err := db.GetUserRoleInGroup(userID, net.OwnerID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return ErrVNetNotFound
			}

			logger.Error("Failed to get user role in group", "userID", userID, "groupID", net.OwnerID, "netID", netID, "error", err)

			return err
		}

		if role != "admin" && role != "owner" {
			return ErrPermissionDenied
		}
	default:
		logger.Error("Invalid net owner type", "ownerID", userID, "netID", netID, "ownerType", net.OwnerType)

		return ErrVNetNotFound
	}

	err = db.UpdateVNetStatusIfNoInterfaces(netID, []string{string(VNetStatusReady), string(VNetStatusUnknown)}, string(VNetStatusPreDeleting))
	if err != nil {
		if errors.Is(err, db.ErrNetNotReady) {
			return ErrVNetNotReady
		}

		if errors.Is(err, db.ErrResourcesInUse) {
			logger.Error("Cannot delete net with active interfaces", "ownerID", userID, "netID", netID)

			return ErrVNetHasActiveInterfaces
		}

		if errors.Is(err, db.ErrNotFound) {
			return ErrVNetNotFound
		}

		logger.Error("Failed to update net status to pre-deleting", "userID", userID, "netID", netID, "error", err)

		return err
	}

	return nil
}

//nolint:revive // vlanware is fine here, we're not considering it as a control flag.
func UpdateNet(userID, vnetID uint, name string, vlanware bool) error {
	net, err := db.GetNetByID(vnetID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ErrVNetNotFound
		}

		logger.Error("Failed to get net by ID", "userID", userID, "vnetID", vnetID, "error", err)

		return err
	}

	switch net.OwnerType {
	case "User":
		if net.OwnerID != userID {
			return ErrVNetNotFound
		}

	case "Group":
		role, err := db.GetUserRoleInGroup(userID, net.OwnerID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return ErrVNetNotFound
			}

			logger.Error("Failed to get user role in group", "userID", userID, "groupID", net.OwnerID, "netID", vnetID, "error", err)

			return err
		}

		if role != "admin" && role != "owner" {
			return ErrPermissionDenied
		}
	default:
		logger.Error("Invalid net owner type", "ownerID", userID, "vnetID", vnetID, "ownerType", net.OwnerType)

		return ErrVNetNotFound
	}

	var nets []db.Net
	if net.OwnerType == "Group" {
		nets, err = db.GetNetsByGroupID(net.OwnerID)
		if err != nil {
			logger.Error("Failed to get nets by group ID", "groupID", net.OwnerID, "error", err)

			return err
		}
	} else {
		nets, err = db.GetNetsByUserID(userID)
		if err != nil {
			logger.Error("Failed to get nets by user ID", "userID", userID, "error", err)

			return err
		}
	}

	if slices.IndexFunc(nets, func(n db.Net) bool { return n.Alias == name && n.ID != vnetID }) != -1 {
		return ErrVNetNameExists
	}

	if net.Status != string(VNetStatusReady) {
		return ErrVNetNotReady
	}

	values := map[string]any{}

	if name != "" {
		values["alias"] = name
	}

	if net.VlanAware != vlanware {
		// If vlanaware is changed, we need to set the status to reconfiguring
		// so that the worker will apply the change
		values["status"] = string(VNetStatusReconfiguring)
		values["vlan_aware"] = vlanware
	}

	if !vlanware {
		n, err := db.AreThereInterfacesWithVlanTagsByVNetID(vnetID)
		if err != nil {
			logger.Error("Failed to check for interfaces with vlan tags", "userID", userID, "vnetID", vnetID, "error", err)

			return err
		}

		if n {
			return ErrVNetHasTaggedInterfaces
		}
	}

	if len(values) == 0 {
		return nil
	}

	updated, err := db.UpdateVNetIfStatus(vnetID, string(VNetStatusReady), values)
	if err != nil {
		logger.Error("Failed to update net", "userID", userID, "vnetID", vnetID, "error", err)

		return err
	}

	if !updated {
		return ErrVNetNotReady
	}

	return nil
}

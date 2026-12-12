package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"samuelemusiani/sasso/server/db"
	"samuelemusiani/sasso/server/proxmox"
)

func getInterfacesForVM(w http.ResponseWriter, r *http.Request) {
	vm := mustGetVMFromContext(r)

	dbIfaces, err := db.GetInterfacesByVMID(vm.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	ifaces := make([]proxmox.Interface, len(dbIfaces))
	for i, dbIface := range dbIfaces {
		ifaces[i] = proxmox.Interface{
			ID:      dbIface.ID,
			LocalID: 0, // Internal use only, not returned
			VNetID:  dbIface.VNetID,
			VlanTag: dbIface.VlanTag,
			IPAdd:   dbIface.IPAdd,
			Gateway: dbIface.Gateway,
			Status:  proxmox.InterfaceStatus(dbIface.Status),
		}
	}

	w.Header().Set("Content-Type", "application/json")

	err = json.NewEncoder(w).Encode(ifaces)
	if err != nil {
		logger.Error("Failed to encode interfaces response", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}
}

func addInterface(w http.ResponseWriter, r *http.Request) {
	vm := mustGetVMFromContext(r)

	if vm.OwnerType == "Group" {
		role := mustGetUserRoleInGroupFromContext(r)
		if role == "member" {
			http.Error(w, "user does not have permission to add interface to this VM", http.StatusForbidden)

			return
		}
	}

	var req struct {
		VNetID  uint   `json:"vnet_id"`
		VlanTag uint16 `json:"vlan_tag"`
		IPAdd   string `json:"ip_add"`
		Gateway string `json:"gateway"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	req.IPAdd = strings.TrimSpace(req.IPAdd)
	req.Gateway = strings.TrimSpace(req.Gateway)

	if vm.LifeTime.Before(time.Now()) {
		http.Error(w, "Cannot add interface to expired VM", http.StatusConflict)

		return
	}

	userID := mustGetUserIDFromContext(r)

	targetNet, err := db.GetNetByID(req.VNetID)
	if err != nil {
		http.Error(w, "vnet not found", http.StatusBadRequest)

		return
	}

	switch targetNet.OwnerType {
	case "User":
		if targetNet.OwnerID != userID {
			http.Error(w, "vnet does not belong to the user", http.StatusForbidden)

			return
		} else if vm.OwnerType == "Group" || vm.OwnerID != targetNet.OwnerID {
			http.Error(w, "VM does not belong to the same user as the vnet", http.StatusForbidden)

			return
		}
	case "Group":
		// TODO: check we could use role := mustGetUserRoleInGroupFromContext(r)?
		// TODO: Check if this is in other parts of the code
		role, err := db.GetUserRoleInGroup(userID, targetNet.OwnerID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				http.Error(w, "group not found or user not in group", http.StatusBadRequest)

				return
			}

			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}

		if role == "member" {
			http.Error(w, "user does not have permission to use this vnet", http.StatusForbidden)

			return
		}

		// This check ensures that interfaces can only be added to VMs that belong
		// to the same group as the vnet.
		if vm.OwnerType != "Group" || vm.OwnerID != targetNet.OwnerID {
			http.Error(w, "VM does not belong to the same group as the vnet", http.StatusForbidden)

			return
		}
	}

	// Only used for the checks, the interface is created below
	candidate := proxmox.Interface{
		ID:      0,
		LocalID: 0, // Internal use only
		VNetID:  req.VNetID,
		VlanTag: req.VlanTag,
		IPAdd:   req.IPAdd,
		Gateway: req.Gateway,
		Status:  "",
	}

	vmMutex := getVMMutex(uint(vm.ID))

	vmMutex.Lock()
	defer vmMutex.Unlock()

	// A restore replaces the network cards of the VM
	bkRequests, err := db.GetBackupRequestsByVMIDStatusAndType(uint(vm.ID), "pending", "restore")
	if err != nil {
		logger.Error("Failed to check for pending backup requests", "vmID", vm.ID, "error", err)
		http.Error(w, "Failed to check for pending backup requests", http.StatusInternalServerError)

		return
	}

	if len(bkRequests) > 0 {
		http.Error(w, "Cannot change interfaces with pending restore backup requests", http.StatusConflict)

		return
	}

	if candidate.Gateway != "" {
		// We need to check if there is already another interface with a gateway
		// on the same VM.
		vmIfaces, err := db.GetInterfacesByVMID(vm.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}

		if slices.ContainsFunc(vmIfaces, func(other db.Interface) bool { return other.Gateway != "" }) {
			http.Error(w, "only one interface with gateway allowed per VM", http.StatusBadRequest)

			return
		}
	}

	if err := proxmox.InterfacesChecks(targetNet, &candidate); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	iface, err := proxmox.NewInterface(uint(vm.ID), req.VNetID, req.VlanTag, req.IPAdd, req.Gateway)
	if err != nil {
		if errors.Is(err, proxmox.ErrInvalidVMState) || errors.Is(err, proxmox.ErrMaxNumberOfInterfaces) || errors.Is(err, proxmox.ErrVNetNotReady) {
			http.Error(w, err.Error(), http.StatusConflict)

			return
		}

		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	err = json.NewEncoder(w).Encode(iface)
	if err != nil {
		logger.Error("Failed to encode new interface response", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}
}

func updateInterface(w http.ResponseWriter, r *http.Request) {
	vm := mustGetVMFromContext(r)

	if vm.OwnerType == "Group" {
		role := mustGetUserRoleInGroupFromContext(r)
		if role == "member" {
			http.Error(w, "user does not have permission to update interface to this VM", http.StatusForbidden)

			return
		}
	}

	if vm.LifeTime.Before(time.Now()) {
		http.Error(w, "Cannot modify interface in expired VM", http.StatusConflict)

		return
	}

	currentIface := mustGetInterfaceFromContext(r)

	var req struct {
		VNetID  *uint   `json:"vnet_id"`
		VlanTag *uint16 `json:"vlan_tag"`
		IPAdd   *string `json:"ip_add"`
		Gateway *string `json:"gateway"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	userID := mustGetUserIDFromContext(r)

	// Starts from the current values; the fields sent in the request replace
	// them below. The status is set by proxmox.UpdateInterface
	var updatedIface = proxmox.Interface{
		ID:      currentIface.ID,
		LocalID: 0, // Internal use only
		VNetID:  currentIface.VNetID,
		VlanTag: currentIface.VlanTag,
		IPAdd:   currentIface.IPAdd,
		Gateway: currentIface.Gateway,
		Status:  "",
	}

	if req.VNetID != nil {
		updatedIface.VNetID = *req.VNetID
	}

	if req.VlanTag != nil {
		updatedIface.VlanTag = *req.VlanTag
	}

	if req.IPAdd != nil {
		updatedIface.IPAdd = *req.IPAdd
	}

	if req.Gateway != nil {
		updatedIface.Gateway = *req.Gateway
	}

	targetNet, err := db.GetNetByID(updatedIface.VNetID)
	if err != nil {
		http.Error(w, "vnet not found", http.StatusBadRequest)

		return
	}

	switch targetNet.OwnerType {
	case "User":
		if targetNet.OwnerID != userID {
			http.Error(w, "vnet does not belong to the user", http.StatusForbidden)

			return
		} else if vm.OwnerType == "Group" || vm.OwnerID != targetNet.OwnerID {
			http.Error(w, "VM does not belong to the same user as the vnet", http.StatusForbidden)

			return
		}
	case "Group":
		role, err := db.GetUserRoleInGroup(userID, targetNet.OwnerID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				http.Error(w, "group not found or user not in group", http.StatusBadRequest)

				return
			}

			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}

		if role == "member" {
			http.Error(w, "user does not have permission to use this vnet", http.StatusForbidden)

			return
		}

		// Interfaces can only be moved to vnets of the same group as the VM
		if vm.OwnerType != "Group" || vm.OwnerID != targetNet.OwnerID {
			http.Error(w, "VM does not belong to the same group as the vnet", http.StatusForbidden)

			return
		}
	}

	vmMutex := getVMMutex(uint(vm.ID))

	vmMutex.Lock()
	defer vmMutex.Unlock()

	// A restore replaces the network cards of the VM
	bkRequests, err := db.GetBackupRequestsByVMIDStatusAndType(uint(vm.ID), "pending", "restore")
	if err != nil {
		logger.Error("Failed to check for pending backup requests", "vmID", vm.ID, "error", err)
		http.Error(w, "Failed to check for pending backup requests", http.StatusInternalServerError)

		return
	}

	if len(bkRequests) > 0 {
		http.Error(w, "Cannot change interfaces with pending restore backup requests", http.StatusConflict)

		return
	}

	if updatedIface.Gateway != "" {
		// We need to check if there is already another interface with a gateway
		// on the same VM.
		vmIfaces, err := db.GetInterfacesByVMID(vm.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)

			return
		}

		if slices.ContainsFunc(vmIfaces, func(other db.Interface) bool { return other.ID != currentIface.ID && other.Gateway != "" }) {
			http.Error(w, "only one interface with gateway allowed per VM", http.StatusBadRequest)

			return
		}
	}

	if err := proxmox.InterfacesChecks(targetNet, &updatedIface); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	if err := proxmox.UpdateInterface(&updatedIface); err != nil {
		if errors.Is(err, proxmox.ErrInterfaceNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)

			return
		} else if errors.Is(err, proxmox.ErrInvalidVMState) || errors.Is(err, proxmox.ErrInvalidInterfaceState) || errors.Is(err, proxmox.ErrVNetNotReady) {
			http.Error(w, err.Error(), http.StatusConflict)

			return
		}

		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func deleteInterface(w http.ResponseWriter, r *http.Request) {
	vm := mustGetVMFromContext(r)

	if vm.OwnerType == "Group" {
		role := mustGetUserRoleInGroupFromContext(r)
		if role == "member" {
			http.Error(w, "user does not have permission to delete interface to this VM", http.StatusForbidden)

			return
		}
	}

	if vm.LifeTime.Before(time.Now()) {
		http.Error(w, "Cannot delete interface in expired VM", http.StatusConflict)

		return
	}

	iface := mustGetInterfaceFromContext(r)

	if err := proxmox.DeleteInterface(iface.ID); err != nil {
		if errors.Is(err, proxmox.ErrInterfaceNotFound) {
			http.Error(w, err.Error(), http.StatusNotFound)

			return
		} else if errors.Is(err, proxmox.ErrInvalidVMState) {
			http.Error(w, err.Error(), http.StatusConflict)

			return
		}

		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

type returnedGenericInterface struct {
	ID       uint   `json:"id"`
	VNetID   uint   `json:"vnet_id"`
	VNetName string `json:"vnet_name"`
	VlanTag  uint16 `json:"vlan_tag"`
	IPAdd    string `json:"ip_add"`
	Gateway  string `json:"gateway"`
	Status   string `json:"status"`
	VMID     uint   `json:"vm_id"`
	VMName   string `json:"vm_name"`

	GroupID   uint   `json:"group_id,omitempty"`
	GroupName string `json:"group_name,omitempty"`
	// User role in the group (e.g., "member", "admin").
	// User is the one requesting the VM.
	GroupRole string `json:"group_role,omitempty"`
}

func getAllInterfaces(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	ifaces, err := db.GetAllInterfacesWithExtrasByUserID(userID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	pIfaces := make([]returnedGenericInterface, len(ifaces))
	for i, iface := range ifaces {
		pIfaces[i] = returnedGenericInterface{
			ID:        iface.ID,
			VNetID:    iface.VNetID,
			VNetName:  iface.VNetName,
			VlanTag:   iface.VlanTag,
			IPAdd:     iface.IPAdd,
			Gateway:   iface.Gateway,
			Status:    iface.Status,
			VMID:      iface.VMID,
			VMName:    iface.VMName,
			GroupID:   iface.GroupID,
			GroupName: iface.GroupName,
			GroupRole: iface.GroupRole,
		}
	}

	w.Header().Set("Content-Type", "application/json")

	err = json.NewEncoder(w).Encode(pIfaces)
	if err != nil {
		logger.Error("Failed to encode all interfaces response", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}
}

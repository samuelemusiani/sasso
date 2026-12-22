package proxmox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	goprox "github.com/luthermonson/go-proxmox"
	"samuelemusiani/sasso/server/db"
)

type VMStatus string

var (
	VMStatusRunning VMStatus = "running"
	VMStatusStopped VMStatus = "stopped"
	VMStatusPaused  VMStatus = "paused"
	VMStatusUnknown VMStatus = "unknown"

	// The pre-status is before the main worker has acknowledged the creation or
	// deletion
	VMStatusPreCreating VMStatus = "pre-creating"
	VMStatusPreDeleting VMStatus = "pre-deleting"

	// This status is then the main worker has taken an action, but the vm
	// is not yet fully cloned or deleted.
	VMStatusCreating VMStatus = "creating"
	VMStatusDeleting VMStatus = "deleting"

	VMStatusPreConfiguring VMStatus = "pre-configuring"
	VMStatusConfiguring    VMStatus = "configuring"

	ErrVMNotFound     = errors.New("VM not found")
	ErrInvalidVMState = errors.New("invalid VM state for this action")
	ErrInvalidVMParam = errors.New("invalid VM parameter")
	ErrVMIDInUse      = errors.New("the ID of the new VM is already used in Proxmox")

	vmNameRegex = regexp.MustCompile(`^[a-zA-Z0-9]+(\.[a-zA-Z0-9]+|-[a-zA-Z0-9]+)*$`)

	vmLifeTimes = []uint{1, 3, 6, 12}

	vmMinCores uint = 1
	vmMinRAM   uint = 512 // in MB
	vmMinDisk  uint = 1   // in GB

	AllVMStates = []VMStatus{
		VMStatusRunning,
		VMStatusStopped,
		VMStatusPaused,
		VMStatusUnknown,
		VMStatusPreCreating,
		VMStatusPreDeleting,
		VMStatusCreating,
		VMStatusDeleting,
		VMStatusPreConfiguring,
		VMStatusConfiguring,
	}
)

type VM struct {
	ID                   uint64    `json:"id"`
	CreatedAt            time.Time `json:"-"`
	Status               string    `json:"status"`
	Name                 string    `json:"name"`
	Notes                string    `json:"notes"`
	Cores                uint      `json:"cores"`
	RAM                  uint      `json:"ram"`
	Disk                 uint      `json:"disk"`
	Template             string    `json:"template"`
	LifeTime             time.Time `json:"lifetime"`
	IncludeGlobalSSHKeys bool      `json:"include_global_ssh_keys"`
	UpgradePackages      bool      `json:"upgrade_packages"`
	OwnerID              uint      `json:"-"`
	OwnerType            string    `json:"-"`

	GroupID   uint   `json:"group_id,omitempty"`   //exhaustruct:optional
	GroupName string `json:"group_name,omitempty"` //exhaustruct:optional
	// User role in the group (e.g., "member", "admin").
	// User is the one requesting the VM.
	GroupRole string `json:"group_role,omitempty"` //exhaustruct:optional
}

type NewVMRequest struct {
	Name                 string
	Notes                string
	Cores                uint
	RAM                  uint
	Disk                 uint
	LifeTime             uint
	IncludeGlobalSSHKeys bool
	UpgradePackages      bool
	Template             string
}

// convertDBVMToVM converts a db.VM to a VM.
// If groupID, groupName, and groupRole want to be set,
// use [convertDBVMToVMForGroup].
func convertDBVMToVM(dbVM *db.VM) *VM {
	return &VM{
		ID:                   dbVM.ID,
		CreatedAt:            dbVM.CreatedAt,
		Status:               dbVM.Status,
		Name:                 dbVM.Name,
		Notes:                dbVM.Notes,
		Cores:                dbVM.Cores,
		RAM:                  dbVM.RAM,
		Disk:                 dbVM.Disk,
		Template:             dbVM.Template,
		LifeTime:             dbVM.LifeTime,
		IncludeGlobalSSHKeys: dbVM.IncludeGlobalSSHKeys,
		UpgradePackages:      dbVM.UpgradePackages,
		OwnerID:              dbVM.OwnerID,
		OwnerType:            dbVM.OwnerType,
	}
}

// convertDBVMToVMForGroup converts a db.VM to a VM and sets the group-related fields.
func convertDBVMToVMForGroup(dbVM *db.VM, groupID uint, groupName, groupRole string) *VM {
	vm := convertDBVMToVM(dbVM)
	vm.GroupID = groupID
	vm.GroupName = groupName
	vm.GroupRole = groupRole

	return vm
}

func GetVMsByUserID(userID uint) ([]VM, error) {
	dbVM, err := db.GetVMsByUserID(userID)
	if err != nil {
		logger.Error("Failed to get VMs by user ID", "userID", userID, "error", err)

		return nil, err
	}

	vms := make([]VM, 0, len(dbVM))
	for _, vm := range dbVM {
		vms = append(vms, *convertDBVMToVM(&vm))
	}

	groups, err := db.GetGroupsByUserID(userID)
	if err != nil {
		logger.Error("Failed to get groups by user ID", "userID", userID, "error", err)

		return nil, err
	}

	for _, g := range groups {
		gvms, err := db.GetVMsByGroupID(g.ID)
		if err != nil {
			logger.Error("Failed to get VMs by group ID", "groupID", g.ID, "error", err)

			return nil, err
		}

		role, err := db.GetUserRoleInGroup(userID, g.ID)
		if err != nil {
			logger.Error("Failed to get user role in group", "userID", userID, "groupID", g.ID, "error", err)

			return nil, err
		}

		for i := range gvms {
			vms = append(vms, *convertDBVMToVMForGroup(&gvms[i], g.ID, g.Name, role))
		}
	}

	return vms, nil
}

func GetVMByID(vmid uint64, userID uint) (*VM, error) {
	dbVM, err := db.GetVMByID(vmid)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, ErrVMNotFound
		}

		logger.Error("Failed to get VM by ID", "vmID", vmid, "error", err)

		return nil, err
	}

	if dbVM.OwnerType == "Group" {
		group, err := db.GetGroupByID(dbVM.OwnerID)
		if err != nil {
			logger.Error("Failed to get group by ID for VM", "groupID", dbVM.OwnerID, "vmID", vmid, "error", err)

			return nil, err
		}

		r, err := db.GetUserRoleInGroup(userID, group.ID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, ErrVMNotFound
			}

			logger.Error("Failed to get user role in group for VM", "userID", userID, "groupID", group.ID, "vmID", vmid, "error", err)

			return nil, err
		}

		return convertDBVMToVMForGroup(dbVM, group.ID, group.Name, r), nil
	}

	return convertDBVMToVM(dbVM), nil
}

// Generate a full VM ID based on the user ID and VM user ID.
func generateFullVMID(ownerType OwnerType, ownerID uint, vmOwnerID uint) (uint64, error) {
	groupBit := 0
	if ownerType == OwnerTypeGroup {
		groupBit = 1
	}

	if float64(ownerID) >= math.Pow10(cClone.VMIDUserDigits) {
		return 0, fmt.Errorf("owner ID %d does not fit in %d digits", ownerID, cClone.VMIDUserDigits)
	}

	if float64(vmOwnerID) >= math.Pow10(cClone.VMIDVMDigits) {
		return 0, errors.Join(ErrInvalidVMParam, fmt.Errorf("no VM ID left for this owner: counter %d does not fit in %d digits", vmOwnerID, cClone.VMIDVMDigits))
	}

	svmid := fmt.Sprintf("%d%0*d%0*d", groupBit, cClone.VMIDUserDigits, ownerID, cClone.VMIDVMDigits, vmOwnerID)
	svmid = strings.Replace(cClone.IDTemplate, "{{vmid}}", svmid, 1)

	if len(svmid) < 3 || len(svmid) > 9 {
		logger.Error("Invalid clone ID template length", "length", len(svmid), "vmid", svmid, "group", ownerType == OwnerTypeGroup, "ownerID", ownerID, "vmOwnerID", vmOwnerID)

		return 0, fmt.Errorf("invalid clone ID template length: %d", len(svmid))
	}

	vmid, err := strconv.ParseUint(svmid, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid clone ID template: %s", svmid)
	}

	return vmid, nil
}

// NewVM creates a new virtual machine for a user or group.
//
// ownerType indicates whether the VM is for a user or a group.
// ownerID is the ID of the user or group that will own the VM.
// userID is the ID of the user requesting the VM creation.
// req contains the parameters for the new VM.
//
// If ownerType is OwnerTypeUser, ownerID and userID must be the same.
func NewVM(ctx context.Context, ownerType OwnerType, ownerID uint, userID uint, req NewVMRequest) (*VM, error) {
	if ownerType == OwnerTypeUser && ownerID != userID {
		panic("ownerID and userID must be the same for OwnerTypeUser in NewVM")
	}

	l := logger.With("userID", userID, "vmName", req.Name)

	if !vmNameRegex.MatchString(req.Name) || len(req.Name) > 16 {
		return nil, errors.Join(ErrInvalidVMParam, errors.New("invalid name"))
	}

	if req.Cores < vmMinCores {
		return nil, errors.Join(ErrInvalidVMParam, errors.New("cores must be at least 1"))
	}

	if req.RAM < vmMinRAM {
		return nil, errors.Join(ErrInvalidVMParam, errors.New("ram must be at least 512 MB"))
	}

	if req.Disk < vmMinDisk {
		return nil, errors.Join(ErrInvalidVMParam, errors.New("disk must be at least 1 GB"))
	}

	template, ok := VMTemplates[req.Template]
	if !ok {
		return nil, errors.Join(ErrInvalidVMParam, errors.New("template name not valid"))
	}

	if !template.Ready {
		return nil, errors.Join(ErrInvalidVMParam, errors.New("template not ready for cloning"))
	}

	if req.Disk < template.DiskSize {
		return nil, errors.Join(ErrInvalidVMParam, fmt.Errorf("disk must be at least %d GB for this template", template.DiskSize))
	}

	if !slices.Contains(vmLifeTimes, req.LifeTime) {
		err := fmt.Errorf("lifetime must be one of the following values: %v", vmLifeTimes)

		return nil, errors.Join(ErrInvalidVMParam, err)
	}

	user, err := db.GetUserByID(userID)
	if err != nil {
		logger.Error("Failed to get user from database", "userID", userID, "error", err)

		return nil, err
	}

	var (
		group *db.Group
		role  string
	)

	if ownerType == OwnerTypeGroup {
		l = l.With("groupID", ownerID)

		// Only an owner or an admin can create a VM in a group. This check
		// comes before every step that reads or writes the group.
		role, err = db.GetUserRoleInGroup(userID, ownerID)
		if errors.Is(err, db.ErrNotFound) {
			l.Warn("User is not a member of the group, cannot create VM")

			return nil, ErrNotFound
		} else if err != nil {
			l.Error("Failed to get user role in group for new VM", "error", err)

			return nil, err
		}

		if role != "admin" && role != "owner" {
			return nil, ErrPermissionDenied
		}

		group, err = db.GetGroupByID(ownerID)
		if err != nil {
			logger.Error("Failed to get group from database", "groupID", ownerID, "error", err)

			return nil, err
		}
	}

	var exists bool
	if ownerType == OwnerTypeGroup {
		exists, err = db.ExistsVMWithGroupIDAndName(ownerID, req.Name)
	} else {
		exists, err = db.ExistsVMWithUserIDAndName(userID, req.Name)
	}

	if err != nil {
		l.Error("Failed to check if VM name exists", "error", err)

		return nil, err
	} else if exists {
		return nil, errors.Join(ErrInvalidVMParam, errors.New("vm name already exists"))
	}

	// The limits of a group are checked by db.NewVMForGroup, together with
	// the creation
	if ownerType == OwnerTypeUser {
		currentResources, err := db.GetVMResourcesByUserID(userID)
		if err != nil {
			l.Error("Failed to get current VM resources from database", "error", err)

			return nil, err
		}

		if exceedsLimit(currentResources.Cores, req.Cores, user.MaxCores) ||
			exceedsLimit(currentResources.RAM, req.RAM, user.MaxRAM) ||
			exceedsLimit(currentResources.Disk, req.Disk, user.MaxDisk) {
			return nil, ErrInsufficientResources
		}
	}

	var ids []uint
	if ownerType == OwnerTypeGroup {
		ids, err = db.GetAllVMsIDsByGroupID(ownerID)
	} else {
		ids, err = db.GetAllVMsIDsByUserID(userID)
	}

	if err != nil {
		l.Error("Failed to get existing VM IDs from database", "error", err)

		return nil, err
	}

	uniqueOwnerID := getLastUsedUniqueOwnerIDInVMs(ids) + 1

	vmid, err := generateFullVMID(ownerType, ownerID, uniqueOwnerID)
	if err != nil {
		l.Error("Failed to generate full VM ID", "error", err)

		return nil, err
	}

	if err := checkVMIDFreeInProxmox(ctx, l, vmid); err != nil {
		return nil, err
	}

	lifeTime := time.Now().AddDate(0, int(req.LifeTime), 0)

	dbNewVMRequest := db.NewVMRequest{
		ID:                   vmid,
		Status:               string(VMStatusPreCreating),
		Name:                 req.Name,
		Notes:                req.Notes,
		Cores:                req.Cores,
		RAM:                  req.RAM,
		Disk:                 req.Disk,
		LifeTime:             lifeTime,
		IncludeGlobalSSHKeys: req.IncludeGlobalSSHKeys,
		UpgradePackages:      req.UpgradePackages,
		Template:             req.Template,
	}

	var dbVM *db.VM
	if ownerType == OwnerTypeGroup {
		dbVM, err = db.NewVMForGroup(dbNewVMRequest, ownerID)
	} else {
		dbVM, err = db.NewVMForUser(dbNewVMRequest, ownerID)
	}

	switch {
	case errors.Is(err, db.ErrInsufficientResources):
		return nil, ErrInsufficientResources
	case errors.Is(err, db.ErrNotFound):
		return nil, ErrNotFound
	case err != nil:
		l.Error("Failed to create new VM in database", "error", err)

		return nil, err
	}

	if ownerType == OwnerTypeGroup {
		return convertDBVMToVMForGroup(dbVM, ownerID, group.Name, role), nil
	}

	return convertDBVMToVM(dbVM), nil
}

// DeleteVM deletes a virtual machine.
//
// ownerType indicates whether the VM belongs to a user or a group.
// ownerID is the ID of the user or group that owns the VM.
// userID is the ID of the user requesting the deletion.
// vmID is the ID of the virtual machine to delete.
//
// If the VM belongs to a user, userID and ownerID must be the same.
func DeleteVM(ownerType OwnerType, ownerID, userID uint, vmID uint64) error {
	if ownerType == OwnerTypeUser && ownerID != userID {
		panic("ownerID and userID must be the same for OwnerTypeUser in DeleteVM")
	}

	var (
		err error
		vm  *db.VM
	)

	switch ownerType {
	case OwnerTypeGroup:
		vm, err = db.GetVMByGroupIDAndVMID(ownerID, vmID)
	case OwnerTypeUser:
		vm, err = db.GetVMByUserIDAndVMID(userID, vmID)
	default:
		return fmt.Errorf("invalid owner type: %v", ownerType)
	}

	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			logger.Warn("VM not found for deletion", "userID", userID, "vmID", vmID)

			return ErrVMNotFound
		}

		logger.Error("Failed to get VM from database for deletion", "userID", userID, "vmID", vmID, "error", err)

		return err
	}

	if ownerType == OwnerTypeGroup {
		role, err := db.GetUserRoleInGroup(userID, ownerID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				logger.Warn("User has no role in group for changing VM status", "userID", userID, "groupID", ownerID, "vmID", vmID)

				return ErrVMNotFound
			}

			logger.Error("Failed to get user role in group for changing VM status", "userID", userID, "groupID", ownerID, "vmID", vmID, "error", err)

			return err
		}

		if ownerType == OwnerTypeGroup && role != "admin" && role != "owner" {
			return ErrPermissionDenied
		}
	}

	vmStates := []string{string(VMStatusRunning), string(VMStatusStopped), string(VMStatusPaused), string(VMStatusUnknown)}

	if !slices.Contains(vmStates, vm.Status) {
		logger.Warn("VM is not in a deletable state", "vmID", vmID, "status", vm.Status)

		return ErrInvalidVMState
	}

	return deleteVMBypass(vmID)
}

// deleteVMBypass sets a VM to pre-deleting without any checks.
func deleteVMBypass(vmID uint64) error {
	if err := db.UpdateVMStatus(vmID, string(VMStatusPreDeleting)); err != nil {
		logger.Error("Failed to update VM status from database", "vmID", vmID, "error", err)

		return err
	}

	logger.Debug("VM set to 'deleting' successfully", "vmID", vmID)

	return nil
}

func changeVMStatusBypass(parentCtx context.Context, vmID uint64, action string) error {
	vm, err := db.GetVMByID(vmID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			logger.Warn("VM not found for changing status", "vmID", vmID)

			return ErrVMNotFound
		}

		logger.Error("Failed to get VM from database for changing status", "vmID", vmID, "error", err)

		return err
	}

	switch action {
	case "start":
		if vm.Status != string(VMStatusStopped) {
			logger.Warn("VM is not in 'stopped' state, cannot start", "vmID", vmID, "status", vm.Status)

			return nil
		}
	case "stop":
		if !slices.Contains([]string{string(VMStatusRunning), string(VMStatusPaused)}, vm.Status) {
			logger.Warn("VM is not in 'running' or 'paused' state, cannot stop", "vmID", vmID, "status", vm.Status)

			return nil
		}
	case "restart":
		if vm.Status != string(VMStatusRunning) {
			logger.Warn("VM is not in 'running' state, cannot restart", "vmID", vmID, "status", vm.Status)

			return nil
		}
	default:
		return ErrInvalidVMState
	}

	if (action == "start" || action == "restart") && vm.LifeTime.Before(time.Now()) {
		logger.Warn("VM lifetime has expired, cannot start or restart", "vmID", vmID, "lifetime", vm.LifeTime)

		return errors.Join(ErrInvalidVMState, errors.New("vm lifetime has expired; cannot start or restart"))
	}

	cluster, err := getProxmoxCluster(parentCtx, client)
	if err != nil {
		logger.Error("Failed to get Proxmox cluster for changing VM status", "vmID", vmID, "error", err)

		return err
	}

	vmNodes, err := mapVMIDToProxmoxNodes(parentCtx, cluster)
	if err != nil {
		logger.Error("Failed to map VM IDs to Proxmox nodes for changing VM status", "vmID", vmID, "error", err)

		return err
	}

	nodeName, exists := vmNodes[vmID]
	if !exists {
		logger.Error("VM ID not found in Proxmox cluster for changing VM status", "vmID", vmID)

		return ErrVMNotFound
	}

	node, err := getProxmoxNode(parentCtx, client, nodeName)
	if err != nil {
		logger.Error("Failed to get Proxmox node for changing VM status", "vmID", vmID, "node", nodeName, "error", err)

		return err
	}

	vmr, err := getProxmoxVM(parentCtx, node, int(vmID))
	if err != nil {
		logger.Error("Failed to get Proxmox VM for changing VM status", "vmID", vmID, "node", nodeName, "error", err)

		return ErrVMNotFound
	}

	switch action {
	case "start":
		if vmr.Status != "stopped" {
			logger.Warn("VM is not in 'stopped' state in Proxmox, cannot start", "vmID", vmID, "node", nodeName, "status", vmr.Status)

			return ErrInvalidVMState
		}
	case "stop":
		if !slices.Contains([]string{"running", "paused"}, vmr.Status) {
			logger.Warn("VM is not in 'running' or 'paused' state in Proxmox, cannot stop", "vmID", vmID, "node", nodeName, "status", vmr.Status)

			return ErrInvalidVMState
		}
	case "restart":
		if vmr.Status != "running" {
			logger.Warn("VM is not in 'running' state in Proxmox, cannot restart", "vmID", vmID, "node", nodeName, "status", vmr.Status)

			return ErrInvalidVMState
		}
	default:
		return ErrInvalidVMState
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)

	var (
		task     *goprox.Task
		vmStatus VMStatus
	)

	switch action {
	case "start":
		task, err = vmr.Start(ctx)
		vmStatus = VMStatusRunning
	case "stop":
		task, err = vmr.Stop(ctx)
		vmStatus = VMStatusStopped
	case "restart":
		task, err = vmr.Reset(ctx)
		vmStatus = VMStatusRunning
	}

	cancel()

	if err != nil {
		logger.Error(fmt.Sprintf("Failed to %s VM in Proxmox", action), "vmID", vmID, "node", nodeName, "error", err)

		return err
	}

	err = waitForProxmoxTaskCompletion(parentCtx, task)
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to %s VM in Proxmox", action), "vmID", vmID, "node", nodeName, "error", err)

		return err
	}

	if err := db.UpdateVMStatus(vmID, string(vmStatus)); err != nil {
		logger.Error("Failed to update VM status from database", "vmID", vmID, "error", err)

		return err
	}

	logger.Debug(fmt.Sprintf("VM %sed successfully", action), "vmID", vmID)

	return nil
}

// ChangeVMStatus changes the status of a virtual machine.
//
// ownerType indicates whether the VM belongs to a user or a group.
// ownerID is the ID of the user or group that owns the VM.
// userID is the ID of the user requesting the change.
// vmID is the ID of the virtual machine.
// action is the action to perform: "start", "stop", or "restart".
//
// If the VM belongs to a user, userID and ownerID must be the same.
func ChangeVMStatus(parentCtx context.Context, ownerType OwnerType, ownerID uint, userID uint, vmID uint64, action string) error {
	if ownerType == OwnerTypeUser && ownerID != userID {
		panic("ownerID and userID must be the same for OwnerTypeUser in ChangeVMStatus")
	}

	var (
		err error
		vm  *db.VM
	)

	if ownerType == OwnerTypeGroup {
		vm, err = db.GetVMByGroupIDAndVMID(ownerID, vmID)
	} else {
		vm, err = db.GetVMByUserIDAndVMID(ownerID, vmID)
	}

	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			logger.Warn("VM not found for changing status", "ownerID", ownerID, "vmID", vmID, "group", ownerType == OwnerTypeGroup)

			return ErrVMNotFound
		}

		logger.Error("Failed to get VM from database for changing status", "userID", userID, "vmID", vmID, "error", err)

		return err
	}

	if ownerType == OwnerTypeGroup {
		role, err := db.GetUserRoleInGroup(userID, ownerID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				logger.Warn("User has no role in group for changing VM status", "userID", userID, "groupID", ownerID, "vmID", vmID)

				return ErrVMNotFound
			}

			logger.Error("Failed to get user role in group for changing VM status", "userID", userID, "groupID", ownerID, "vmID", vmID, "error", err)

			return err
		}

		if ownerType == OwnerTypeGroup && role != "admin" && role != "owner" {
			return ErrPermissionDenied
		}
	}

	vmStates := []string{string(VMStatusRunning), string(VMStatusStopped), string(VMStatusPaused)}
	if !slices.Contains(vmStates, vm.Status) {
		logger.Warn("VM is not in a valid state for changing status", "vmID", vmID, "status", vm.Status)

		return ErrInvalidVMState
	}

	return changeVMStatusBypass(parentCtx, vmID, action)
}

func TestEndpointClone(ctx context.Context) {
	select {
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
		return
	}

	for {
		timeToWait := 5

		if !isProxmoxReachable {
			timeToWait = 20
		}

		select {
		case <-time.After(time.Duration(timeToWait) * time.Second):
		case <-ctx.Done():
			return
		}

		if !isProxmoxReachable {
			continue
		}

		cluster, err := getProxmoxCluster(ctx, client)
		if err != nil {
			logger.Error("failed to get Proxmox cluster in endpoint clone", "error", err)

			continue
		}

		vmMap, err := mapVMIDToProxmoxNodes(ctx, cluster)
		if err != nil {
			logger.Error("failed to map VMIDs to proxmox nodes")

			continue
		}

		nodeCache := make(map[string]*goprox.Node)

		var pnode *goprox.Node

		for name, template := range VMTemplates {
			select {
			case <-ctx.Done():
				return
			default:
			}

			nodeName, ok := vmMap[template.VMID]
			if !ok {
				logger.Error("template not found in proxmox cluster. disabling it", "name", name, "vmid", template.VMID)

				template.Ready = false

				continue
			}

			pnode, ok = nodeCache[nodeName]
			if !ok {
				pnode, err = getProxmoxNode(ctx, client, nodeName)
				if err != nil {
					logger.Error("failed to get proxmox node. disabling template", "node", nodeName, "name", name, "vmid", template.VMID, "error", err)

					template.Ready = false

					continue
				}

				nodeCache[nodeName] = pnode
			}

			err = verifyVMTemplate(ctx, name, pnode)
			if err != nil {
				logger.Error("error verifying vm template. disabling it", "name", name, "vmid", template.VMID, "error", err)

				template.Ready = false

				continue
			}

			template.Ready = true
		}
	}
}

// checkVMIDFreeInProxmox refuses an ID used by a VM left in Proxmox without
// a row: the worker would not clone onto it, so the user is told now whom to
// ask. If Proxmox cannot be asked, the worker's check still holds.
func checkVMIDFreeInProxmox(ctx context.Context, l *slog.Logger, vmid uint64) error {
	cluster, err := getProxmoxCluster(ctx, client)
	if err != nil {
		l.Warn("Failed to check whether the new VM ID is used in Proxmox", "vmid", vmid, "error", err)

		return nil
	}

	resources, err := getProxmoxResources(ctx, cluster, "vm")
	if err != nil {
		l.Warn("Failed to check whether the new VM ID is used in Proxmox", "vmid", vmid, "error", err)

		return nil
	}

	if slices.ContainsFunc(resources, func(r *goprox.ClusterResource) bool { return r.VMID == vmid }) {
		l.Error("New VM ID already used in Proxmox by a VM without a row", "vmid", vmid)

		return fmt.Errorf("%w: VM ID %d. Please contact an administrator, who must remove that VM from Proxmox before you can create a new VM", ErrVMIDInUse, vmid)
	}

	return nil
}

func verifyVMTemplate(ctx context.Context, templateName string, node *goprox.Node) error {
	template, ok := VMTemplates[templateName]
	if !ok {
		return fmt.Errorf("template not found for given name. %s", templateName)
	}

	vm, err := getProxmoxVM(ctx, node, int(template.VMID))
	if err != nil {
		return fmt.Errorf("failed to get Proxmox VM with vmid %d: %w", template.VMID, err)
	}

	if len(vm.VirtualMachineConfig.Nets) > 0 {
		return fmt.Errorf("template must not have network cards. vmid = %d", template.VMID)
	}

	if vm.VirtualMachineConfig.SSHKeys != "" {
		return fmt.Errorf("template must not have SSH keys. vmid = %d", template.VMID)
	}

	s, ok := vm.VirtualMachineConfig.SCSIs["scsi0"]
	if !ok {
		return fmt.Errorf("template must have a scsi0 disk. vmid = %d", template.VMID)
	}

	size, err := getSizeFromStorageString(s)
	if err != nil {
		return fmt.Errorf("failed to parse storage from VM config. vmid = %d. storage = %s. %w", template.VMID, s, err)
	}

	if size == 0 {
		return fmt.Errorf("template disk size must be at least 1 GB. vmid = %d", template.VMID)
	}

	template.DiskSize = size

	template.VM = vm

	return nil
}

func UpdateVMLifetime(vmid uint64, extendBy uint) error {
	vm, err := db.GetVMByID(vmid)
	if err != nil {
		logger.Error("Failed to get VM from database for updating lifetime", "vmID", vmid, "error", err)

		return err
	}

	if extendBy == 0 || extendBy > 3 {
		return errors.Join(ErrInvalidVMParam, errors.New("extend_by must be 1, 2 or 3"))
	}

	months := int(extendBy / 2)

	days := int((extendBy % 2) * 15)
	if vm.LifeTime.After(time.Now().AddDate(0, months, days)) {
		return errors.Join(ErrInvalidVMParam, errors.New("cannot update lifetime. Too soon"))
	}

	err = db.UpdateVMLifetime(vmid, vm.LifeTime.AddDate(0, int(extendBy), 0))
	if err != nil {
		if errors.Is(err, db.ErrInsufficientResources) {
			return ErrInsufficientResources
		}

		return fmt.Errorf("failed to update VM lifetime in database: %w", err)
	}

	return nil
}

// UpdateVM sets the name and the cloud-init options of a stopped VM and sets it
// to pre-configuring, so the worker applies them in Proxmox before the VM can
// be started.
func UpdateVM(vmid uint64, name string, includeGlobalSSHKeys, upgradePackages bool) error {
	if !vmNameRegex.MatchString(name) || len(name) > 16 {
		return errors.Join(ErrInvalidVMParam, errors.New("invalid name"))
	}

	vm, err := db.GetVMByID(vmid)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ErrVMNotFound
		}

		logger.Error("Failed to get VM from database for updating", "vmID", vmid, "error", err)

		return err
	}

	if vm.Name == name && vm.IncludeGlobalSSHKeys == includeGlobalSSHKeys && vm.UpgradePackages == upgradePackages {
		return nil
	}

	if vm.Status != string(VMStatusStopped) {
		return ErrInvalidVMState
	}

	if vm.Name != name {
		var exists bool
		if vm.OwnerType == "Group" {
			exists, err = db.ExistsVMWithGroupIDAndName(vm.OwnerID, name)
		} else {
			exists, err = db.ExistsVMWithUserIDAndName(vm.OwnerID, name)
		}

		if err != nil {
			logger.Error("Failed to check if VM name exists", "vmID", vmid, "error", err)

			return err
		} else if exists {
			return errors.Join(ErrInvalidVMParam, errors.New("vm name already exists"))
		}
	}

	updated, err := db.UpdateVMIfStatus(vmid, string(VMStatusStopped), name, includeGlobalSSHKeys, upgradePackages, string(VMStatusPreConfiguring))
	if err != nil {
		logger.Error("Failed to update VM in database", "vmID", vmid, "error", err)

		return err
	}

	if !updated {
		return ErrInvalidVMState
	}

	return nil
}

func exceedsLimit(used, add, limit uint) bool {
	return add > limit || used > limit-add
}

// VMs for a single user or group have a unique ID that is incremented. This
// is used to generate the full VM ID. This function takes all the existing
// VM IDs for a user or group and returns the highest unique owner ID used.
// We do this here because it's based on the template and the DB should
// not need to know about that.
//
// IMPORTANT: this function *panics* if the clone ID template is invalid.
func getLastUsedUniqueOwnerIDInVMs(ids []uint) uint {
	var maxID uint

	for _, id := range ids {
		uniqueOwnerID, err := getUniqueOwnerIDInVM(id)
		if err != nil {
			logger.Error("Failed to get unique owner ID of VM", "id", id, "error", err)

			continue
		}

		maxID = max(maxID, uniqueOwnerID)
	}

	return maxID
}

// Like above (getLastUsedUniqueOwnerIDInVMs), but for a single VM ID.
func getUniqueOwnerIDInVM(id uint) (uint, error) {
	// like 600{{vmid}} or 60{{vmid}}0
	first := strings.Index(cClone.IDTemplate, "{{vmid}}")
	if first == -1 {
		panic("invalid clone ID template")
	}

	start := first + 1 + cClone.VMIDUserDigits
	end := start + cClone.VMIDVMDigits

	sid := strconv.Itoa(int(id))
	if len(sid) != len(cClone.IDTemplate)-len("{{vmid}}")+end-first {
		return 0, fmt.Errorf("invalid VM ID in database: %d", id)
	}

	sUniqueID := sid[start:end]

	uniqueOwnerID, err := strconv.Atoi(sUniqueID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert unique owner ID to integer: %w", err)
	}

	return uint(uniqueOwnerID), nil
}

func UpdateVMResources(parentCtx context.Context, vmid uint64, cores, ram, disk uint) error {
	vm, err := db.GetVMByID(vmid)
	if err != nil {
		logger.Error("Failed to get VM from database for updating resources", "vmID", vmid, "error", err)

		return err
	}

	if vm.Status != string(VMStatusStopped) {
		logger.Warn("VM is not stopped, cannot update resources", "vmID", vmid, "status", vm.Status)

		return ErrInvalidVMState
	}

	if cores < vmMinCores {
		return errors.Join(ErrInvalidVMParam, errors.New("cores must be at least 1"))
	}

	if ram < vmMinRAM {
		return errors.Join(ErrInvalidVMParam, errors.New("ram must be at least 512 MB"))
	}

	if vm.Disk > disk {
		return errors.Join(ErrInvalidVMParam, errors.New("disk size can only be increased"))
	}

	var group *db.Group
	if vm.OwnerType == "Group" {
		group, err = db.GetGroupByID(vm.OwnerID)
		if err != nil {
			logger.Error("Failed to get group from database for updating VM resources", "groupID", vm.OwnerID, "vmID", vmid, "error", err)

			return err
		}
	}

	var currentResources db.Resources
	if group != nil {
		currentResources, err = db.GetVMResourcesByGroupID(group.ID)
		if err != nil {
			logger.Error("Failed to get current VM resources from database for group", "groupID", group.ID, "error", err)

			return err
		}
	} else {
		currentResources, err = db.GetVMResourcesByUserID(vm.OwnerID)
		if err != nil {
			logger.Error("Failed to get current VM resources from database for user", "userID", vm.OwnerID, "error", err)

			return err
		}
	}

	var maxResources db.ResourcesWithNets
	if group != nil {
		maxResources, err = db.GetGroupResourceLimits(group.ID)
		if err != nil {
			logger.Error("Failed to get group resource limits from database", "groupID", group.ID, "error", err)

			return err
		}
	} else {
		user, err := db.GetUserByID(vm.OwnerID)
		if err != nil {
			logger.Error("Failed to get user from database for updating VM resources", "userID", vm.OwnerID, "vmID", vmid, "error", err)

			return err
		}

		maxResources = db.ResourcesWithNets{
			Cores: user.MaxCores,
			RAM:   user.MaxRAM,
			Disk:  user.MaxDisk,
		}
	}

	if exceedsLimit(currentResources.Cores-vm.Cores, cores, maxResources.Cores) ||
		exceedsLimit(currentResources.RAM-vm.RAM, ram, maxResources.RAM) ||
		exceedsLimit(currentResources.Disk-vm.Disk, disk, maxResources.Disk) {
		return ErrInsufficientResources
	}

	// The DB status can say 'stopped' while the VM runs, for example if it was
	// started directly in Proxmox.
	cluster, err := getProxmoxCluster(parentCtx, client)
	if err != nil {
		logger.Error("Failed to get Proxmox cluster for updating VM resources", "vmID", vmid, "error", err)

		return err
	}

	vmNodes, err := mapVMIDToProxmoxNodes(parentCtx, cluster)
	if err != nil {
		logger.Error("Failed to map VM IDs to Proxmox nodes for updating VM resources", "vmID", vmid, "error", err)

		return err
	}

	nodeName, exists := vmNodes[vmid]
	if !exists {
		logger.Error("VM ID not found in Proxmox cluster for updating VM resources", "vmID", vmid)

		return ErrVMNotFound
	}

	node, err := getProxmoxNode(parentCtx, client, nodeName)
	if err != nil {
		logger.Error("Failed to get Proxmox node for updating VM resources", "vmID", vmid, "node", nodeName, "error", err)

		return err
	}

	vmr, err := getProxmoxVM(parentCtx, node, int(vmid))
	if err != nil {
		logger.Error("Failed to get Proxmox VM for updating VM resources", "vmID", vmid, "node", nodeName, "error", err)

		return ErrVMNotFound
	}

	if vmr.Status != string(VMStatusStopped) {
		logger.Warn("VM is not stopped in Proxmox, cannot update resources", "vmID", vmid, "node", nodeName, "status", vmr.Status)

		return ErrInvalidVMState
	}

	err = db.UpdateVMResourcesWithinLimits(vmid, cores, ram, disk)

	switch {
	case errors.Is(err, db.ErrInsufficientResources):
		return ErrInsufficientResources
	case errors.Is(err, db.ErrNotFound):
		return ErrNotFound
	case err != nil:
		logger.Error("Failed to update VM resources in database", "vmID", vmid, "error", err)

		return err
	}

	err = db.UpdateVMStatus(vmid, string(VMStatusPreConfiguring))
	if err != nil {
		logger.Error("Failed to update VM status to pre-configuring in database", "vmID", vmid, "error", err)

		return err
	}

	return nil
}

package proxmox

import (
	"errors"
	"net/netip"
	"slices"
	"sync"

	"github.com/seancfoley/ipaddress-go/ipaddr"
	"samuelemusiani/sasso/server/db"
)

type InterfaceStatus string

var (
	InterfaceStatusUnknown        InterfaceStatus = "unknown"
	InterfaceStatusPreCreating    InterfaceStatus = "pre-creating"
	InterfaceStatusCreating       InterfaceStatus = "creating"
	InterfaceStatusPreDeleting    InterfaceStatus = "pre-deleting"
	InterfaceStatusDeleting       InterfaceStatus = "deleting"
	InterfaceStatusReady          InterfaceStatus = "ready"
	InterfaceStatusPreConfiguring InterfaceStatus = "pre-configuring"
	InterfaceStatusConfiguring    InterfaceStatus = "configuring"

	ErrInterfaceNotFound      = errors.New("interface not found")
	ErrInvalidInterfaceConfig = errors.New("invalid interface configuration")
	ErrMaxNumberOfInterfaces  = errors.New("maximum number of interfaces reached for this VM")
	ErrInvalidInterfaceState  = errors.New("interface is not in a valid state for this operation")

	InterfaceNumberMutex = sync.Mutex{}

	AllInterfaceStates = []InterfaceStatus{
		InterfaceStatusUnknown,
		InterfaceStatusPreCreating,
		InterfaceStatusCreating,
		InterfaceStatusPreDeleting,
		InterfaceStatusDeleting,
		InterfaceStatusReady,
		InterfaceStatusPreConfiguring,
		InterfaceStatusConfiguring,
	}
)

type Interface struct {
	ID      uint            `json:"id"`
	LocalID uint            `json:"-"` // Internal use only
	VNetID  uint            `json:"vnet_id"`
	VlanTag uint16          `json:"vlan_tag"`
	IPAdd   string          `json:"ip_add"`
	Gateway string          `json:"gateway"`
	Status  InterfaceStatus `json:"status"`
}

var goodVMStatesForInterfacesManipulation = []VMStatus{VMStatusRunning, VMStatusStopped, VMStatusPaused, VMStatusPreConfiguring, VMStatusConfiguring}

func NewInterface(vmid uint, vnetID uint, vlanTag uint16, ipAdd string, gateway string) (*Interface, error) {
	vm, err := db.GetVMByID(uint64(vmid))
	if err != nil {
		logger.Error("Failed to get VM by ID", "VMID", vmid, "error", err)

		return nil, err
	}

	if !slices.Contains(goodVMStatesForInterfacesManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to add an interface", "VMID", vmid, "status", vm.Status)

		return nil, ErrInvalidVMState
	}

	InterfaceNumberMutex.Lock()
	defer InterfaceNumberMutex.Unlock()

	ifaceNumber, err := db.CountInterfacesOnVM(vmid)
	if err != nil {
		logger.Error("Failed to count interfaces on VM", "VMID", vmid, "error", err)

		return nil, err
	}

	if ifaceNumber >= 32 {
		logger.Error("VM has reached the maximum number of interfaces", "VMID", vmid)

		return nil, ErrMaxNumberOfInterfaces
	}

	iface, err := db.NewInterface(vmid, vnetID, vlanTag, ipAdd, gateway, string(InterfaceStatusPreCreating), string(VNetStatusReady))
	if err != nil {
		if errors.Is(err, db.ErrNetNotReady) || errors.Is(err, db.ErrNotFound) {
			return nil, ErrVNetNotReady
		}

		logger.Error("Failed to create new interface", "error", err)

		return nil, err
	}

	return InterfaceFromDB(iface), nil
}

func InterfaceFromDB(dbIface *db.Interface) *Interface {
	return &Interface{
		ID:      dbIface.ID,
		LocalID: dbIface.ID,
		VNetID:  dbIface.VNetID,
		VlanTag: dbIface.VlanTag,
		IPAdd:   dbIface.IPAdd,
		Gateway: dbIface.Gateway,
		Status:  InterfaceStatus(dbIface.Status),
	}
}

func DeleteInterface(id uint) error {
	i, err := db.GetInterfaceByID(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ErrInterfaceNotFound
		}

		logger.Error("Failed to get interface by ID", "interfaceID", id, "error", err)

		return err
	}

	vm, err := db.GetVMByID(uint64(i.VMID))
	if err != nil {
		logger.Error("Failed to get VM by ID", "VMID", i.VMID, "error", err)

		return err
	}

	if !slices.Contains(goodVMStatesForInterfacesManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to add an interface", "VMID", i.VMID, "status", vm.Status)

		return ErrInvalidVMState
	}

	// A row that never got a card is deleted here: its LocalID names no card
	deleted, err := db.DeleteInterfaceIfStatus(id, string(InterfaceStatusPreCreating))
	if err != nil {
		logger.Error("Failed to delete interface", "interfaceID", id, "error", err)

		return err
	}

	if deleted {
		return nil
	}

	err = db.UpdateInterfaceStatus(id, string(InterfaceStatusPreDeleting))
	if err != nil {
		logger.Error("Failed to set interface status to pre-deleting", "interfaceID", id, "error", err)

		return err
	}

	return nil
}

func UpdateInterface(iface *Interface) error {
	dbIface, err := db.GetInterfaceByID(iface.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return ErrInterfaceNotFound
		}

		logger.Error("Failed to get interface by ID", "interfaceID", iface.ID, "error", err)

		return err
	}

	vm, err := db.GetVMByID(uint64(dbIface.VMID))
	if err != nil {
		logger.Error("Failed to get VM by ID", "VMID", dbIface.VMID, "error", err)

		return err
	}

	if !slices.Contains(goodVMStatesForInterfacesManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to update an interface", "VMID", dbIface.VMID, "status", vm.Status)

		return ErrInvalidVMState
	}

	if InterfaceStatus(dbIface.Status) != InterfaceStatusReady {
		logger.Error("Interface is not in a valid state to be updated", "interfaceID", iface.ID, "status", dbIface.Status)

		return ErrInvalidInterfaceState
	}

	dbIface.VNetID = iface.VNetID
	dbIface.VlanTag = iface.VlanTag
	dbIface.IPAdd = iface.IPAdd
	dbIface.Gateway = iface.Gateway
	dbIface.Status = string(InterfaceStatusPreConfiguring)

	err = db.UpdateInterfaceIfNetStatus(dbIface, string(InterfaceStatusReady), string(VNetStatusReady))
	if err != nil {
		if errors.Is(err, db.ErrNetNotReady) || errors.Is(err, db.ErrNotFound) {
			return ErrVNetNotReady
		}

		if errors.Is(err, db.ErrInterfaceStatusChanged) {
			return ErrInvalidInterfaceState
		}

		logger.Error("Failed to update interface", "interfaceID", iface.ID, "error", err)

		return err
	}

	return nil
}

func InterfacesChecks(net *db.Net, iface *Interface) error {
	if !net.VlanAware && iface.VlanTag != 0 {
		return errors.New("vlan_tag must be 0 for non-vlan-aware vnets")
	}

	if iface.VlanTag > 4094 {
		return errors.New("vlan_tag must be between 0 (untagged) and 4094")
	}

	prefix, err := netip.ParsePrefix(iface.IPAdd)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() < 8 {
		return errors.New("ip_add must be an IPv4 address with a prefix length between 8 and 32")
	}

	if iface.Gateway == "" {
		return nil
	}

	// Gateway checks

	gw, err := netip.ParseAddr(iface.Gateway)
	if err != nil || !gw.Is4() {
		return errors.New("gateway must be an IPv4 address without a subnet mask")
	}

	reqIPAdd := ipaddr.NewIPAddressString(iface.IPAdd)

	zero, err := reqIPAdd.GetAddress().ToZeroHost()
	if err != nil {
		return errors.New("failed to get zero host address from ip_add")
	}

	reqGateway := ipaddr.NewIPAddressString(iface.Gateway).GetAddress()
	if !zero.PrefixContains(reqGateway) {
		return errors.New("gateway must be within ip subnet")
	}

	host, err := reqIPAdd.ToHostAddress()
	if err != nil {
		return errors.New("failed to get host address from ip_add")
	}

	if host.Equal(reqGateway) {
		return errors.New("gateway cannot be the same as ip_add")
	}

	return nil
}

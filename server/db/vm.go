package db

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

type VM struct {
	ID        uint64 `gorm:"primaryKey"`
	CreatedAt time.Time
	UpdatedAt time.Time

	Status string `gorm:"type:varchar(20);not null;default:'unknown';check:status IN ('running','stopped','paused','unknown','deleting','creating','pre-deleting','pre-creating','configuring','pre-configuring')"`

	Name     string `gorm:"type:varchar(20);not null"`
	Notes    string `gorm:"type:text;not null;default:''"`
	Cores    uint   `gorm:"not null;default:1"`
	RAM      uint   `gorm:"not null;default:1024"`
	Disk     uint   `gorm:"not null"`
	Template string `gorm:"not null"`

	LifeTime time.Time `gorm:"not null"`

	IncludeGlobalSSHKeys bool `gorm:"not null"`
	// SSHKeysApplied is the SHA-256 of the cloud-init sshkeys value last
	// applied to the VM in Proxmox, nil if none was applied.
	SSHKeysApplied *string `gorm:"type:varchar(64)"`

	// UpgradePackages makes cloud-init upgrade the packages of the VM
	UpgradePackages bool `gorm:"not null"`

	OwnerID   uint   `gorm:"not null;index"`
	OwnerType string `gorm:"not null;index"`

	Interfaces              []Interface                `gorm:"foreignKey:VMID;constraint:OnDelete:CASCADE"`
	ExpirationNotifications []VMExpirationNotification `gorm:"foreignKey:VMID;constraint:OnDelete:CASCADE"`
}

type Resources struct {
	Cores uint `gorm:"not null"`
	RAM   uint `gorm:"not null"`
	Disk  uint `gorm:"not null"`
}

func GetVMsByUserID(userID uint) ([]VM, error) {
	var vms []VM

	result := db.Where("owner_id = ? AND owner_type = ?", userID, "User").Find(&vms)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get VMs by user ID: %w", result.Error)
	}

	return vms, nil
}

func GetVMsByGroupID(groupID uint) ([]VM, error) {
	var vms []VM

	result := db.Where("owner_id = ? AND owner_type = ?", groupID, "Group").Find(&vms)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get VMs by group ID: %w", result.Error)
	}

	return vms, nil
}

func ExistsVMWithUserIDAndName(userID uint, name string) (bool, error) {
	return existsVMWithOwnerIDAndName(userID, "User", name)
}

func ExistsVMWithGroupIDAndName(groupID uint, name string) (bool, error) {
	return existsVMWithOwnerIDAndName(groupID, "Group", name)
}

// Returns true if a VM with the given userID and name exists
func existsVMWithOwnerIDAndName(ownerID uint, ownerType, name string) (bool, error) {
	var count int64

	result := db.Model(&VM{}).Where("owner_id = ? AND owner_type = ? AND name = ?", ownerID, ownerType, name).
		Count(&count)
	if result.Error != nil {
		return false, fmt.Errorf("failed to check existence of VM by owner ID and name: %w", result.Error)
	}

	return count > 0, nil
}

type NewVMRequest struct {
	ID                   uint64
	Status               string
	Name                 string
	Notes                string
	Cores                uint
	RAM                  uint
	Disk                 uint
	LifeTime             time.Time
	IncludeGlobalSSHKeys bool
	UpgradePackages      bool
	Template             string
}

func vmFromNewVMRequest(req NewVMRequest, ownerID uint, ownerType string) VM {
	return VM{
		ID:                   req.ID,
		Status:               req.Status,
		Name:                 req.Name,
		Notes:                req.Notes,
		Cores:                req.Cores,
		RAM:                  req.RAM,
		Disk:                 req.Disk,
		Template:             req.Template,
		LifeTime:             req.LifeTime,
		IncludeGlobalSSHKeys: req.IncludeGlobalSSHKeys,
		UpgradePackages:      req.UpgradePackages,
		OwnerID:              ownerID,
		OwnerType:            ownerType,
	}
}

func NewVMForUser(req NewVMRequest, ownerID uint) (*VM, error) {
	return newvm(vmFromNewVMRequest(req, ownerID, "User"))
}

// NewVMForGroup creates the VM only if it fits in the free resources of the
// group. The row of the group stays locked until the VM is created, so two
// managers of the group can't both use the same free resources.
func NewVMForGroup(req NewVMRequest, ownerID uint) (*VM, error) {
	vm := vmFromNewVMRequest(req, ownerID, "Group")

	err := db.Transaction(func(tx *gorm.DB) error {
		err := lockGroupTransaction(tx, ownerID)
		if err != nil {
			return err
		}

		freeResources, err := getFreeResourcesForGroupIDTransaction(tx, ownerID)
		if err != nil {
			return fmt.Errorf("failed to get free resources: %w", err)
		}

		// A request of 2^63 or more is negative as an int, so we compare
		// as uint after checking that the free resources are not negative
		if freeResources.Cores < 0 || uint(freeResources.Cores) < vm.Cores ||
			freeResources.RAM < 0 || uint(freeResources.RAM) < vm.RAM ||
			freeResources.Disk < 0 || uint(freeResources.Disk) < vm.Disk {
			return ErrInsufficientResources
		}

		err = tx.Create(&vm).Error
		if err != nil {
			return fmt.Errorf("failed to create VM: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &vm, nil
}

func newvm(vm VM) (*VM, error) {
	result := db.Create(&vm)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to create VM: %w", result.Error)
	}

	return &vm, nil
}

func GetVMByID(vmID uint64) (*VM, error) {
	var vm VM

	result := db.First(&vm, vmID)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("failed to get VM by ID: %w", result.Error)
	}

	return &vm, nil
}

// DeleteVMByID deletes the VM row together with its backup requests.
func DeleteVMByID(vmID uint64) error {
	return db.Transaction(func(tx *gorm.DB) error {
		err := tx.Where("vm_id = ?", vmID).Delete(&BackupRequest{}).Error
		if err != nil {
			return fmt.Errorf("failed to delete backup requests of VM: %w", err)
		}

		result := tx.Delete(&VM{}, vmID)
		if result.Error != nil {
			return fmt.Errorf("failed to delete VM by ID: %w", result.Error)
		}

		if result.RowsAffected == 0 {
			return ErrNotFound
		}

		return nil
	})
}

func UpdateVMStatus(vmID uint64, status string) error {
	result := db.Model(&VM{ID: vmID}).Update("status", status)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}

		return fmt.Errorf("failed to update VM status: %w", result.Error)
	}

	return nil
}

func UpdateVMSSHKeysApplied(vmID uint64, hash *string) error {
	err := db.Model(&VM{ID: vmID}).UpdateColumn("ssh_keys_applied", hash).Error
	if err != nil {
		return fmt.Errorf("failed to update applied SSH keys of VM: %w", err)
	}

	return nil
}

func UpdateVMStatusIfStatus(vmID uint64, fromStatus, status string) (bool, error) {
	result := db.Model(&VM{}).Where("id = ? AND status = ?", vmID, fromStatus).Update("status", status)
	if result.Error != nil {
		return false, fmt.Errorf("failed to update VM status: %w", result.Error)
	}

	return result.RowsAffected == 1, nil
}

func UpdateVMIfStatus(vmID uint64, fromStatus, name string, includeGlobalSSHKeys, upgradePackages bool, status string) (bool, error) {
	result := db.Model(&VM{}).Where("id = ? AND status = ?", vmID, fromStatus).
		Updates(map[string]any{
			"name":                    name,
			"include_global_ssh_keys": includeGlobalSSHKeys,
			"upgrade_packages":        upgradePackages,
			"status":                  status,
		})
	if result.Error != nil {
		return false, fmt.Errorf("failed to update VM: %w", result.Error)
	}

	return result.RowsAffected == 1, nil
}

func UpdateVMStatusIfLifeTime(vmID uint64, lifeTime time.Time, status string) (bool, error) {
	result := db.Model(&VM{}).Where("id = ? AND life_time = ?", vmID, lifeTime).Update("status", status)
	if result.Error != nil {
		return false, fmt.Errorf("failed to update VM status: %w", result.Error)
	}

	return result.RowsAffected == 1, nil
}

func UpdateVMResources(vmID uint64, cores, ram, disk uint) error {
	result := db.Model(&VM{ID: vmID}).
		UpdateColumns(VM{Cores: cores, RAM: ram, Disk: disk})

	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}

		return fmt.Errorf("failed to update VM resources: %w", result.Error)
	}

	return nil
}

// UpdateVMResourcesWithinLimits is like UpdateVMResources, but it returns
// ErrInsufficientResources if the new size does not fit in the free resources
// of the owner of the VM. The current size of the VM counts as free. For a
// group, the row of the group stays locked until the end.
func UpdateVMResourcesWithinLimits(vmID uint64, cores, ram, disk uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var vm VM

		err := tx.First(&vm, vmID).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}

			return fmt.Errorf("failed to find VM: %w", err)
		}

		if vm.OwnerType == "Group" {
			err = lockGroupTransaction(tx, vm.OwnerID)
			if err != nil {
				return err
			}
		}

		var freeResources FreeResourcesWithNets

		switch vm.OwnerType {
		case "User":
			freeResources, err = getFreeResourcesForUserIDTransaction(tx, vm.OwnerID)
		case "Group":
			freeResources, err = getFreeResourcesForGroupIDTransaction(tx, vm.OwnerID)
		}

		if err != nil {
			return fmt.Errorf("failed to get free resources: %w", err)
		}

		freeCores := freeResources.Cores + int(vm.Cores)
		freeRAM := freeResources.RAM + int(vm.RAM)
		freeDisk := freeResources.Disk + int(vm.Disk)

		// A request of 2^63 or more is negative as an int, so we compare
		// as uint after checking that the free resources are not negative
		if freeCores < 0 || uint(freeCores) < cores ||
			freeRAM < 0 || uint(freeRAM) < ram ||
			freeDisk < 0 || uint(freeDisk) < disk {
			return ErrInsufficientResources
		}

		err = tx.Model(&vm).
			UpdateColumns(VM{Cores: cores, RAM: ram, Disk: disk}).Error
		if err != nil {
			return fmt.Errorf("failed to update VM resources: %w", err)
		}

		return nil
	})
}

// UpdateVMDisk updates only the disk size of the VM, leaving cores and RAM
// untouched.
func UpdateVMDisk(vmID uint64, disk uint) error {
	result := db.Model(&VM{}).Where("id = ?", vmID).Update("disk", disk)
	if result.Error != nil {
		return fmt.Errorf("failed to update VM disk: %w", result.Error)
	}

	if result.RowsAffected == 0 {
		return ErrNotFound
	}

	return nil
}

func GetVMByUserIDAndVMID(userID uint, vmID uint64) (*VM, error) {
	return getVMByOwnerIDAndVMID(userID, "User", vmID)
}

func GetVMByGroupIDAndVMID(groupID uint, vmID uint64) (*VM, error) {
	return getVMByOwnerIDAndVMID(groupID, "Group", vmID)
}

func getVMByOwnerIDAndVMID(ownerID uint, ownerType string, vmID uint64) (*VM, error) {
	var vm VM

	result := db.Where("owner_id = ? AND owner_type = ? AND id = ?", ownerID, ownerType, vmID).First(&vm)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("failed to get VM by owner ID and VM ID: %w", result.Error)
	}

	return &vm, nil
}

func GetVMsWithStatus(status string) ([]VM, error) {
	var vms []VM

	result := db.Where("status = ?", status).Find(&vms)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get VMs with status: %w", result.Error)
	}

	return vms, nil
}

func GetVMsWithStates(states []string) ([]VM, error) {
	var vms []VM

	result := db.Where("status IN ?", states).Find(&vms)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get VMs with states: %w", result.Error)
	}

	return vms, nil
}

func GetAllActiveVMsWithUnknown() ([]VM, error) {
	return GetVMsWithStates([]string{"running", "stopped", "paused", "unknown"})
}

func GetVMResourcesByUserID(userID uint) (Resources, error) {
	return getVMResourcesByOwner(userID, "User")
}

func GetVMResourcesByGroupID(groupID uint) (Resources, error) {
	return getVMResourcesByOwner(groupID, "Group")
}

func getVMResourcesByOwner(ownerID uint, ownerType string) (Resources, error) {
	var result Resources

	err := db.Model(&VM{}).
		Select("SUM(cores) as cores, SUM(ram) as ram, SUM(disk) as disk").
		Where("owner_id = ? AND owner_type = ?", ownerID, ownerType).Scan(&result).Error
	if err != nil {
		return Resources{}, fmt.Errorf("failed to get VM resources by owner: %w", err)
	}

	return result, nil
}

func GetResourcesActiveVMsByUserID(userID uint) (Resources, error) {
	return getResourcesActiveVMsByOwner(userID, "User")
}

func GetResourcesActiveVMsByGroupID(groupID uint) (Resources, error) {
	return getResourcesActiveVMsByOwner(groupID, "Group")
}

func getResourcesActiveVMsByOwner(ownerID uint, ownerType string) (Resources, error) {
	var result Resources

	err := db.Model(&VM{}).
		Select("SUM(cores) as cores, SUM(ram) as ram, SUM(disk) as disk").
		Where("owner_id = ? AND owner_type = ? AND status = ?", ownerID, ownerType, "running").Scan(&result).Error
	if err != nil {
		return Resources{}, fmt.Errorf("failed to get resources of active VMs by owner: %w", err)
	}

	return result, nil
}

type StatusCount struct {
	Status string
	Count  int64
}

func CountVMsWithStates() ([]StatusCount, error) {
	var counts []StatusCount

	result := db.Model(&VM{}).
		Select("status, COUNT(*) as count").
		Group("status").
		Scan(&counts)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to count VMs with states: %w", result.Error)
	}

	return counts, nil
}

func GetVMsWithLifetimesLessThanAndStatusIN(t time.Time, states []string) ([]VM, error) {
	var vms []VM

	result := db.Where("life_time < ? AND status IN ?", t, states).Find(&vms)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get VMs with lifetimes less than and status in: %w", result.Error)
	}

	return vms, nil
}

func UpdateVMLifetime(vmID uint64, newLifetime time.Time) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var vm VM

		err := tx.First(&vm, vmID).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}

			return fmt.Errorf("failed to find VM: %w", err)
		}

		var freeResources FreeResourcesWithNets

		switch vm.OwnerType {
		case "User":
			freeResources, err = getFreeResourcesForUserIDTransaction(tx, vm.OwnerID)
		case "Group":
			freeResources, err = getFreeResourcesForGroupIDTransaction(tx, vm.OwnerID)
		}

		if err != nil {
			return fmt.Errorf("failed to get free resources: %w", err)
		}

		// If free resources are negative, it means that the user/group is over
		// quota and we should not allow extending the VM lifetime
		if freeResources.Cores < 0 ||
			freeResources.RAM < 0 ||
			freeResources.Disk < 0 {
			return ErrInsufficientResources
		}

		res := tx.Model(&VM{}).Where("id = ?", vmID).Update("life_time", newLifetime)
		if res.Error != nil {
			return fmt.Errorf("failed to update VM lifetime: %w", res.Error)
		}

		if res.RowsAffected == 0 {
			return ErrNotFound
		}

		return nil
	})
}

func GetAllVMsIDsByUserID(userID uint) ([]uint, error) {
	return getAllVMsIDsByOwner(userID, "User")
}

func GetAllVMsIDsByGroupID(goupID uint) ([]uint, error) {
	return getAllVMsIDsByOwner(goupID, "Group")
}

func getAllVMsIDsByOwner(ownerID uint, ownerType string) ([]uint, error) {
	var ids []uint

	err := db.Model(&VM{}).
		Where("owner_id = ? AND owner_type = ?", ownerID, ownerType).
		Pluck("id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get all VM IDs by owner: %w", err)
	}

	return ids, nil
}

type VMExpirationNotification struct {
	ID         uint64 `gorm:"primaryKey"`
	VMID       uint64 `gorm:"not null;index"`
	DaysBefore uint   `gorm:"not null"`
	// LifeTime is the VM lifetime this notification was written for. After a
	// renewal the old rows no longer match and are ignored.
	LifeTime time.Time
}

func NewVMExpirationNotification(vmID uint64, daysBefore uint, lifeTime time.Time) (*VMExpirationNotification, error) {
	notification := &VMExpirationNotification{
		VMID:       vmID,
		DaysBefore: daysBefore,
		LifeTime:   lifeTime,
	}

	result := db.Create(notification)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to create VM expiration notification: %w", result.Error)
	}

	return notification, nil
}

// GetVMExpirationNotifications returns the notifications of the VM written for
// the given lifetime.
func GetVMExpirationNotifications(vmID uint64, lifeTime time.Time) ([]VMExpirationNotification, error) {
	var notifications []VMExpirationNotification

	result := db.Where("vm_id = ? AND life_time = ?", vmID, lifeTime).Find(&notifications)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get VM expiration notifications: %w", result.Error)
	}

	return notifications, nil
}

func CountGroupVMs(groupID uint) (int64, error) {
	var count int64

	result := db.Model(&VM{}).Where("owner_id = ? AND owner_type = ?", groupID, "Group").Count(&count)
	if result.Error != nil {
		return 0, fmt.Errorf("failed to count group VMs: %w", result.Error)
	}

	return count, nil
}

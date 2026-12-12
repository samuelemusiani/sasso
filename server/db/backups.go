package db

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

type BackupRequest struct {
	ID        uint `gorm:"primaryKey"`
	CreatedAt time.Time
	UpdatedAt time.Time

	Type   string  `gorm:"type:varchar(20);not null;check:type IN ('create','restore','delete')"`
	Status string  `gorm:"type:varchar(20);not null;default:'pending';check:status IN ('pending','completed','failed')"`
	Volid  *string `gorm:"default:null"`
	VMID   uint    `gorm:"not null"`

	// Failed attempts of the worker before a Proxmox task existed
	Attempts uint `gorm:"not null;default:0"`

	OwnerID   uint   `gorm:"not null;index"`
	OwnerType string `gorm:"not null;index"`

	// For creation
	Name  string `gorm:"not null"`
	Notes string `gorm:"not null"`
}

func initBackupRequests() error {
	if err := db.AutoMigrate(&BackupRequest{}); err != nil {
		return fmt.Errorf("failed to migrate backup_requests table: %w", err)
	}

	return nil
}

func GetBackupRequestByID(id uint) (*BackupRequest, error) {
	var backupRequest BackupRequest

	result := db.First(&backupRequest, id)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("failed to get backup request by ID: %w", result.Error)
	}

	return &backupRequest, nil
}

func NewBackupRequestForUser(backupType, status string, vmID, userID uint, name, notes string) (*BackupRequest, error) {
	return NewBackupRequestWithVolidForUser(backupType, status, nil, vmID, userID, name, notes)
}

func NewBackupRequestForGroup(backupType, status string, vmID, groupID uint, name, notes string) (*BackupRequest, error) {
	return NewBackupRequestWithVolidForGroup(backupType, status, nil, vmID, groupID, name, notes)
}

func NewBackupRequestWithVolidForUser(backupType, status string, volid *string, vmID, userID uint, name, notes string) (*BackupRequest, error) {
	return newBackupRequestWithVolid(backupType, status, volid, vmID, userID, "User", name, notes)
}

func NewBackupRequestWithVolidForGroup(backupType, status string, volid *string, vmID, groupID uint, name, notes string) (*BackupRequest, error) {
	return newBackupRequestWithVolid(backupType, status, volid, vmID, groupID, "Group", name, notes)
}

func newBackupRequestWithVolid(backupType, status string, volid *string, vmID, ownerID uint, ownerType, name, notes string) (*BackupRequest, error) {
	backupRequest := &BackupRequest{
		Type:      backupType,
		Status:    status,
		VMID:      vmID,
		Volid:     volid,
		OwnerID:   ownerID,
		OwnerType: ownerType,
		Name:      name,
		Notes:     notes,
	}

	result := db.Create(backupRequest)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to create backup request: %w", result.Error)
	}

	return backupRequest, nil
}

func UpdateBackupRequestStatus(id uint, status string) error {
	result := db.Model(&BackupRequest{ID: id}).Update("status", status)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) || result.RowsAffected == 0 {
			return ErrNotFound
		}

		return fmt.Errorf("failed to update backup request status: %w", result.Error)
	}

	return nil
}

// CountBackupRequestAttempt counts a failed attempt of a pending request and
// fails it at the maxAttempts-th.
func CountBackupRequestAttempt(id uint, maxAttempts uint) error {
	err := db.Model(&BackupRequest{}).Where("id = ? AND status = ?", id, "pending").
		Updates(map[string]any{
			"attempts": gorm.Expr("attempts + 1"),
			"status":   gorm.Expr("CASE WHEN attempts + 1 >= ? THEN 'failed' ELSE status END", maxAttempts),
		}).Error
	if err != nil {
		return fmt.Errorf("failed to count backup request attempt: %w", err)
	}

	return nil
}

func GetBackupRequestWithStatusAndType(status, t string) ([]BackupRequest, error) {
	var backupRequests []BackupRequest

	result := db.Where("status = ? AND type = ?", status, t).Find(&backupRequests)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get backup requests by status and type: %w", result.Error)
	}

	return backupRequests, nil
}

// GetBackupRequestsByUserID returns backup requests for a user.
// If status is empty, it will return all backup requests for the user.
// If vmid is not 0, it will return backup requests for the user and vmid.
func GetBackupRequestsByUserID(userID uint, status string, vmid uint) ([]BackupRequest, error) {
	return getBackupRequestsByOwnerID(userID, "User", status, vmid)
}

// GetBackupRequestsByGroupID returns backup requests for a group.
// If status is empty, it will return all backup requests for the group.
// If vmid is not 0, it will return backup requests for the group and vmid.
func GetBackupRequestsByGroupID(groupID uint, status string, vmid uint) ([]BackupRequest, error) {
	return getBackupRequestsByOwnerID(groupID, "Group", status, vmid)
}

// if status is empty, it will return all backup requests
// if vmid is not 0, it will return backup requests for the owner and vmid
func getBackupRequestsByOwnerID(ownerID uint, ownerType, status string, vmid uint) ([]BackupRequest, error) {
	var backupRequests []BackupRequest

	q := db.Where("owner_id = ? AND owner_type = ?", ownerID, ownerType)
	if status != "" {
		q = q.Where("status = ?", status)
	}

	if vmid != 0 {
		q = q.Where("vm_id = ?", vmid)
	}

	result := q.Find(&backupRequests)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get backup requests by owner ID: %w", result.Error)
	}

	return backupRequests, nil
}

func IsAPendingBackupRequest(vmID uint) (bool, error) {
	var count int64

	result := db.Model(&BackupRequest{}).
		Where("vm_id = ? AND status = ?", vmID, "pending").
		Count(&count)
	if result.Error != nil {
		return false, fmt.Errorf("failed to check for pending backup request: %w", result.Error)
	}

	return count > 0, nil
}

func IsAPendingBackupRequestWithVolid(vmID uint, volid string) (bool, error) {
	var count int64

	result := db.Model(&BackupRequest{}).
		Where("vm_id = ? AND volid = ? AND status = ?", vmID, volid, "pending").
		Count(&count)
	if result.Error != nil {
		return false, fmt.Errorf("failed to check for pending backup request with volid: %w", result.Error)
	}

	return count > 0, nil
}

func GetBackupRequestsByVMIDStatusAndType(vmID uint, status, t string) ([]BackupRequest, error) {
	var backupRequests []BackupRequest

	result := db.Where("vm_id = ? AND status = ? AND type = ?", vmID, status, t).Find(&backupRequests)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to get backup requests by VM ID, status and type: %w", result.Error)
	}

	return backupRequests, nil
}

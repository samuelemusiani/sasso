package proxmox

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/luthermonson/go-proxmox"
	"samuelemusiani/sasso/server/db"
)

type Backup struct {
	// ID is the Volid hashed
	ID        string    `json:"id"`
	Ctime     time.Time `json:"ctime"`
	CanDelete bool      `json:"can_delete"`
	Name      string    `json:"name"`
	Notes     string    `json:"notes"`
	Protected bool      `json:"protected"`
}

type ReturnBackupRequest struct {
	ID        uint      `json:"id"`
	CreatedAt time.Time `json:"created_at"`

	BackupID string `json:"backup_id"`
	Type     string `json:"type"`
	Status   string `json:"status"`
	VMID     uint   `json:"vm_id"`

	Name  string `json:"name,omitempty"`
	Notes string `json:"notes,omitempty"`

	OwnerType string `json:"-"`
	OwnerID   uint   `json:"-"`
}

const (
	maxBackupsPerUser          = 4
	maxProtectedBackupsPerUser = 4

	// backupRequestMaxAge is the age after which the worker fails a backup
	// request that is still pending.
	backupRequestMaxAge = 24 * time.Hour

	// backupRequestMaxAttempts is the number of failed attempts after which
	// the worker fails a backup request.
	backupRequestMaxAttempts = 5
)

// volidAction represents the action to be performed on a volid
type volidAction int

const (
	// volidActionSearch simply searches for the volid
	volidActionSearch volidAction = iota
	// volidActionDelete searches the volid and ensures it can be deleted
	volidActionDelete
)

var (
	BackupRequestStatusPending   = "pending"
	BackupRequestStatusCompleted = "completed"
	BackupRequestStatusFailed    = "failed"

	BackupRequestTypeCreate  = "create"
	BackupRequestTypeRestore = "restore"
	BackupRequestTypeDelete  = "delete"

	BackupSassoString = "sasso-user-backup"

	ErrBackupNotFound             = errors.New("backup_not_found")
	ErrCantDeleteBackup           = errors.New("cant_delete_backup")
	ErrPendingBackupRequest       = errors.New("pending_backup_request")
	ErrMaxBackupsReached          = errors.New("max_backups_reached")
	ErrMaxProtectedBackupsReached = errors.New("max_protected_backups_reached")
	ErrBackupNameTooLong          = errors.New("backup_name_too_long")
	ErrBackupNameInvalid          = errors.New("backup_name_invalid")
	ErrBackupNotesTooLong         = errors.New("backup_notes_too_long")
	ErrBackupDiskTooLarge         = errors.New("backup_disk_too_large")

	// Proxmox accepts only a few escapes and {{...}} variables in the vzdump
	// notes-template, so the name must not need JSON escaping
	backupNameRegex = regexp.MustCompile(`^[A-Za-z0-9 ._-]+$`)
)

var goodVMStatesForBackupManipulation = []VMStatus{VMStatusRunning, VMStatusStopped, VMStatusPaused}

func ListBackups(parentCtx context.Context, vmID uint64, since time.Time) ([]Backup, error) {
	vm, err := db.GetVMByID(vmID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, ErrVMNotFound
		}

		logger.Error("failed to get VM by ID", "VMID", vmID, "error", err)

		return nil, err
	}

	if !slices.Contains(goodVMStatesForBackupManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to list backups", "VMID", vmID, "status", vm.Status)

		return nil, ErrInvalidVMState
	}

	_, mcontent, err := fetchBackups(parentCtx, vmID, since)
	if err != nil {
		return nil, err
	}

	backups := make([]Backup, 0, len(mcontent))
	for _, item := range mcontent {
		sv := mustCalculateSecretVolid(item.Volid)

		var (
			name, notes string
			canDelete   bool
		)

		bkn, err := parseBackupNotes(item.Notes)
		if err != nil {
			name = "unknown"
			notes = ""
			canDelete = false
		} else {
			name = bkn.Name
			notes = bkn.Notes
			canDelete = bkn.SassoVerifier == BackupSassoString && !bool(item.Protected)
		}

		backups = append(backups, Backup{
			ID:        sv,
			Ctime:     time.Unix(int64(item.Ctime), 0),
			CanDelete: canDelete,
			Name:      name,
			Notes:     notes,
			Protected: bool(item.Protected),
		})
	}

	return backups, nil
}

func CreateBackup(parentCtx context.Context, userID uint, groupID *uint, vmID uint64, name, notes string) (uint, error) {
	switch {
	case len(name) > 40:
		return 0, ErrBackupNameTooLong
	case !backupNameRegex.MatchString(name):
		return 0, ErrBackupNameInvalid
	case len(notes)*4/3 > 800:
		return 0, ErrBackupNotesTooLong
	}

	// The worker sends these notes to Proxmox as notes-template (max 1024)
	ownerID, ownerType := userID, "User"
	if groupID != nil {
		ownerID, ownerType = *groupID, "Group"
	}

	bkNotes, err := generateBackNotes(name, notes, ownerID, ownerType)
	if err != nil {
		return 0, err
	} else if len(bkNotes) > 1024 {
		return 0, ErrBackupNotesTooLong
	}

	isPending, err := db.IsAPendingBackupRequest(uint(vmID))
	if err != nil {
		logger.Error("failed to check for pending backup requests", "error", err)

		return 0, err
	}

	if isPending {
		return 0, ErrPendingBackupRequest
	}

	vm, err := db.GetVMByID(vmID)
	if err != nil {
		logger.Error("failed to get VM by ID", "VMID", vmID, "error", err)

		return 0, err
	}

	if !slices.Contains(goodVMStatesForBackupManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to list backups", "VMID", vmID, "status", vm.Status)

		return 0, ErrInvalidVMState
	}

	_, mcontent, err := fetchBackups(parentCtx, vmID, vm.CreatedAt)
	if err != nil {
		logger.Error("failed to list backups", "error", err)

		return 0, err
	}

	count := 0

	for _, i := range mcontent {
		bkn, err := parseBackupNotes(i.Notes)
		if err != nil {
			continue
		}

		if groupID != nil {
			if bkn.OwnerID == *groupID {
				count++
			}
		} else {
			if bkn.OwnerID == userID {
				count++
			}
		}
	}

	if count >= maxBackupsPerUser {
		return 0, ErrMaxBackupsReached
	}

	var bkr *db.BackupRequest
	if groupID != nil {
		bkr, err = db.NewBackupRequestForGroup(BackupRequestTypeCreate, BackupRequestStatusPending, uint(vmID), *groupID, name, notes)
	} else {
		bkr, err = db.NewBackupRequestForUser(BackupRequestTypeCreate, BackupRequestStatusPending, uint(vmID), userID, name, notes)
	}

	if err != nil {
		logger.Error("failed to create backup request", "error", err)

		return 0, err
	}

	return bkr.ID, nil
}

func DeleteBackup(parentCtx context.Context, userID uint, groupID *uint, vmID uint64, backupid string, since time.Time) (uint, error) {
	isPending, err := db.IsAPendingBackupRequest(uint(vmID))
	if err != nil {
		logger.Error("failed to check for pending backup requests", "error", err)

		return 0, err
	}

	if isPending {
		return 0, ErrPendingBackupRequest
	}

	vm, err := db.GetVMByID(vmID)
	if err != nil {
		logger.Error("failed to get VM by ID", "VMID", vmID, "error", err)

		return 0, err
	}

	if !slices.Contains(goodVMStatesForBackupManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to list backups", "VMID", vmID, "status", vm.Status)

		return 0, ErrInvalidVMState
	}

	volid, err := findVolid(parentCtx, vmID, backupid, since, volidActionDelete, nil)
	if err != nil {
		return 0, err
	}

	var bkr *db.BackupRequest
	if groupID != nil {
		bkr, err = db.NewBackupRequestWithVolidForGroup(BackupRequestTypeDelete, BackupRequestStatusPending, &volid, uint(vmID), *groupID, "", "")
	} else {
		bkr, err = db.NewBackupRequestWithVolidForUser(BackupRequestTypeDelete, BackupRequestStatusPending, &volid, uint(vmID), userID, "", "")
	}

	if err != nil {
		logger.Error("failed to create backup request", "error", err)

		return 0, err
	}

	return bkr.ID, nil
}

// GetBackupRequestsByUserID returns all backup requests of a user with the
// given status. If status is empty, it returns all backup requests regardless
// of their status. If vmid is not 0, it returns only backup requests related to the given VM ID.
func GetBackupRequestsByUserID(userID uint, status string, vmid uint) ([]ReturnBackupRequest, error) {
	return getBackupRequestsByOwnerIDAndType(userID, "user", status, vmid)
}

// GetBackupRequestsByGroupID returns all backup requests of a group with the
// given status. If status is empty, it returns all backup requests regardless
// of their status. If vmid is not 0, it returns only backup requests related to the given VM ID.
func GetBackupRequestsByGroupID(groupID uint, status string, vmid uint) ([]ReturnBackupRequest, error) {
	return getBackupRequestsByOwnerIDAndType(groupID, "group", status, vmid)
}

// if status is empty, it returns all backup requests regardless of their status.
// if vmid is not 0, it returns only backup requests related to the given VM ID.
func getBackupRequestsByOwnerIDAndType(ownerID uint, ownerType, status string, vmid uint) ([]ReturnBackupRequest, error) {
	var (
		backupRequests []db.BackupRequest
		err            error
	)

	switch ownerType {
	case "user":
		backupRequests, err = db.GetBackupRequestsByUserID(ownerID, status, vmid)
	case "group":
		backupRequests, err = db.GetBackupRequestsByGroupID(ownerID, status, vmid)
	default:
		panic("invalid owner type")
	}

	if err != nil {
		return nil, fmt.Errorf("failed to get backup requests by owner ID and type. ownerID: %d, ownerType: %s, error: %w", ownerID, ownerType, err)
	}

	returnBackupRequests := make([]ReturnBackupRequest, 0, len(backupRequests))

	for _, item := range backupRequests {
		var sv string

		if item.Volid != nil {
			sv = mustCalculateSecretVolid(*item.Volid)
		}

		rq := ReturnBackupRequest{
			ID:        item.ID,
			CreatedAt: item.CreatedAt,
			BackupID:  sv,
			Type:      item.Type,
			Status:    item.Status,
			VMID:      item.VMID,
			Name:      item.Name,
			Notes:     item.Notes,
			OwnerType: item.OwnerType,
			OwnerID:   item.OwnerID,
		}

		returnBackupRequests = append(returnBackupRequests, rq)
	}

	return returnBackupRequests, nil
}

func GetBackupRequestByID(id uint) (*ReturnBackupRequest, error) {
	backupRequest, err := db.GetBackupRequestByID(id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("failed to get backup request by ID. id: %d, error: %w", id, err)
	}

	var backupID string

	if backupRequest.Volid != nil {
		backupID = mustCalculateSecretVolid(*backupRequest.Volid)
	}

	return &ReturnBackupRequest{
		ID:        backupRequest.ID,
		CreatedAt: backupRequest.CreatedAt,
		BackupID:  backupID,
		Type:      backupRequest.Type,
		Status:    backupRequest.Status,
		VMID:      backupRequest.VMID,
		Name:      backupRequest.Name,
		Notes:     backupRequest.Notes,
		OwnerType: backupRequest.OwnerType,
		OwnerID:   backupRequest.OwnerID,
	}, nil
}

func RestoreBackup(parentCtx context.Context, userID uint, groupID *uint, vmID uint64, backupid string, since time.Time) (uint, error) {
	isPending, err := db.IsAPendingBackupRequest(uint(vmID))
	if err != nil {
		logger.Error("failed to check for pending backup requests", "error", err)

		return 0, err
	}

	if isPending {
		return 0, ErrPendingBackupRequest
	}

	vm, err := db.GetVMByID(vmID)
	if err != nil {
		logger.Error("failed to get VM by ID", "VMID", vmID, "error", err)

		return 0, err
	}

	if !slices.Contains(goodVMStatesForBackupManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to list backups", "VMID", vmID, "status", vm.Status)

		return 0, ErrInvalidVMState
	}

	node, mcontent, err := fetchBackups(parentCtx, vmID, since)
	if err != nil {
		return 0, err
	}

	volid, err := findVolid(parentCtx, vmID, backupid, since, volidActionSearch, mcontent)
	if err != nil {
		return 0, err
	}

	// A restore recreates the disk at the size it had at backup time. A
	// backup with a disk larger than the current one would grow the disk
	// without any limit check, so it is refused. The worker repeats this
	// check before restoring; this one only gives a clear answer to the user.
	// Sasso/Prxmox does not allow to shrink the disk, but
	// - if we have a VM A with disk 10GB
	// - we make a backup
	// - then we increse it to 20GB
	// - make a second backup
	// - restore the first backup
	// Then, restoring the second backup, would end up in this situation.
	bkConfig, err := getProxmoxBackupConfig(parentCtx, node, volid)
	if err != nil {
		logger.Error("failed to get backup config", "VMID", vmID, "volid", volid, "error", err)

		return 0, err
	}

	bkDisk, err := getSizeFromStorageString(bkConfig.SCSI0)
	if err != nil {
		logger.Error("failed to get disk size of backup", "VMID", vmID, "volid", volid, "error", err)

		return 0, err
	}

	if bkDisk > vm.Disk {
		return 0, ErrBackupDiskTooLarge
	}

	var bkr *db.BackupRequest
	if groupID != nil {
		bkr, err = db.NewBackupRequestWithVolidForGroup(BackupRequestTypeRestore, BackupRequestStatusPending, &volid, uint(vmID), *groupID, "", "")
	} else {
		bkr, err = db.NewBackupRequestWithVolidForUser(BackupRequestTypeRestore, BackupRequestStatusPending, &volid, uint(vmID), userID, "", "")
	}

	if err != nil {
		logger.Error("failed to create backup request", "error", err)

		return 0, err
	}

	return bkr.ID, nil
}

// Proxmox node is returned only for optimization purposes as often the caller
// needs it right after calling this function.
func fetchBackups(parentCtx context.Context, vmID uint64, since time.Time) (node *proxmox.Node, scontent []*proxmox.StorageContent, err error) {
	cluster, err := getProxmoxCluster(parentCtx, client)
	if err != nil {
		return nil, nil, err
	}

	m, err := mapVMIDToProxmoxNodes(parentCtx, cluster)
	if err != nil {
		return nil, nil, err
	}

	nodeName, ok := m[vmID]
	if !ok {
		return nil, nil, ErrVMNotFound
	}

	node, err = getProxmoxNode(parentCtx, client, nodeName)
	if err != nil {
		return nil, nil, err
	}

	s, err := getProxmoxStorage(parentCtx, node, cBackup.Storage)
	if err != nil {
		return nil, nil, err
	}

	mcontent, err := getProxmoxStorageBackups(parentCtx, s, uint(vmID))
	if err != nil {
		return nil, nil, err
	}

	nContent := make([]*proxmox.StorageContent, 0, len(mcontent))
	// As the content returns everything, we need to filter only the backups that
	// actually belong to the VM.
	// The time check is done to avoid listing old backups (before the VM was assigned to the user)
	// as the VMID can be reused.
	for _, item := range mcontent {
		if time.Unix(int64(item.Ctime), 0).After(since) {
			nContent = append(nContent, item)
		}
	}

	return node, nContent, nil
}

// findVolid looks for the volid of a backup given its hashed ID. The backup
// must be related to the given VM ID and must be created after the given time.
// If action is volidActionDelete, it also checks if the backup can be deleted.
// If mcontent is nil, it will be fetched inside the function. Mcontent can be
// provided to optimize multiple calls to this function.
func findVolid(parentCtx context.Context, vmID uint64, backupid string, since time.Time, action volidAction, mcontent []*proxmox.StorageContent) (string, error) {
	if mcontent == nil {
		var err error

		_, mcontent, err = fetchBackups(parentCtx, vmID, since)
		if err != nil {
			return "", err
		}
	}

	for _, item := range mcontent {
		if mustCalculateSecretVolid(item.Volid) == backupid {
			bkn, err := parseBackupNotes(item.Notes)
			if err != nil && action == volidActionDelete {
				continue
			}

			if action == volidActionDelete && (bkn.SassoVerifier != BackupSassoString || bool(item.Protected)) {
				return "", ErrCantDeleteBackup
			}

			return item.Volid, nil
		}
	}

	return "", ErrBackupNotFound
}

type BackupNotes struct {
	Name          string `json:"name"`
	Notes         string `json:"notes"`
	OwnerID       uint   `json:"owner_id"`
	OwnerType     string `json:"owner_type"`
	SassoVerifier string `json:"sasso_verifier"`
}

func generateBackNotes(name, notes string, ownerID uint, ownerType string) (string, error) {
	base64Notes := base64.StdEncoding.EncodeToString([]byte(notes))
	bn := BackupNotes{
		Name:          name,
		Notes:         base64Notes,
		OwnerID:       ownerID,
		OwnerType:     ownerType,
		SassoVerifier: BackupSassoString,
	}

	b, err := json.Marshal(bn)
	if err != nil {
		return "", err
	}

	return string(b), nil
}

func parseBackupNotes(notes string) (*BackupNotes, error) {
	var bn BackupNotes

	err := json.Unmarshal([]byte(notes), &bn)
	if err != nil {
		return nil, err
	}

	decodedNotes, err := base64.StdEncoding.DecodeString(bn.Notes)
	if err != nil {
		return nil, err
	}

	bn.Notes = string(decodedNotes)

	return &bn, nil
}

//nolint:revive // protected is fine here, we're not considering it as a control flag.
func ProtectBackup(parentCtx context.Context, userID, vmID uint64, backupid string, since time.Time, protected bool) (bool, error) {
	vm, err := db.GetVMByID(vmID)
	if err != nil {
		logger.Error("failed to get VM by ID", "VMID", vmID, "error", err)

		return false, err
	}

	if !slices.Contains(goodVMStatesForBackupManipulation, VMStatus(vm.Status)) {
		logger.Error("VM is not in a valid state to list backups", "VMID", vmID, "status", vm.Status)

		return false, ErrInvalidVMState
	}

	// We only need to check the upper limit if we are trying to protect a backup
	node, mcontent, err := fetchBackups(parentCtx, vmID, since)
	if err != nil {
		logger.Error("failed to list backups", "error", err)

		return false, err
	}

	if protected {
		count := 0

		for _, i := range mcontent {
			if bool(i.Protected) {
				count++
			}
		}

		if count >= maxProtectedBackupsPerUser {
			return false, ErrMaxProtectedBackupsReached
		}
	}

	volid, err := findVolid(parentCtx, vmID, backupid, since, volidActionSearch, mcontent)
	if err != nil {
		return false, err
	}

	pending, err := db.IsAPendingBackupRequestWithVolid(uint(vmID), volid)
	if err != nil {
		logger.Error("failed to check for pending backup requests", "error", err)

		return false, err
	}

	if pending {
		return false, ErrPendingBackupRequest
	}

	s, err := getProxmoxStorage(parentCtx, node, cBackup.Storage)
	if err != nil {
		return false, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	isSuccessful, err := s.ChangeProtection(ctx, protected, volid)

	cancel()

	if err != nil {
		logger.Error("Failed to change backup protection", "error", err)

		return false, err
	}

	if !isSuccessful {
		logger.Error("Failed to change backup protection: operation not successful")

		return false, errors.New("operation_not_successful")
	}

	return true, nil
}

func calculateSecretVolid(volid string) (string, error) {
	h := hmac.New(sha256.New, nonce)

	_, err := h.Write([]byte(volid))
	if err != nil {
		return "", fmt.Errorf("failed to hash backup volid. volid: %s, error: %w", volid, err)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func mustCalculateSecretVolid(volid string) string {
	secretVolid, err := calculateSecretVolid(volid)
	if err != nil {
		panic(fmt.Sprintf("failed to calculate secret volid: %v", err))
	}

	return secretVolid
}

package db

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Group struct {
	ID        uint `gorm:"primaryKey"`
	CreatedAt time.Time
	UpdatedAt time.Time

	Name        string `gorm:"uniqueIndex;not null"`
	Description string

	// Read-only field populated via join
	// Role of the user that is querying the groups
	Role string `gorm:"->"`

	VMs            []VM            `gorm:"polymorphic:Owner;polymorphicValue:Group"`
	Nets           []Net           `gorm:"polymorphic:Owner;polymorphicValue:Group"`
	PortForwards   []PortForward   `gorm:"polymorphic:Owner;polymorphicValue:Group"`
	BackupRequests []BackupRequest `gorm:"polymorphic:Owner;polymorphicValue:Group"`

	Users     []User          `gorm:"many2many:user_groups;"`
	Resources []GroupResource `gorm:"foreignKey:GroupID"`
}

type UserGroup struct {
	UserID    uint `gorm:"primaryKey"`
	GroupID   uint `gorm:"primaryKey"`
	CreatedAt time.Time
	Role      string // e.g., "member", "admin", "owner"
}

var lastUserGroupTableUpdate = time.Time{}

func (*UserGroup) AfterUpdate(_ *gorm.DB) (err error) {
	lastUserGroupTableUpdate = time.Now()

	return nil
}

func (*UserGroup) AfterCreate(_ *gorm.DB) (err error) {
	lastUserGroupTableUpdate = time.Now()

	return nil
}

func (*UserGroup) AfterDelete(_ *gorm.DB) (err error) {
	lastUserGroupTableUpdate = time.Now()

	return nil
}

func GetLastUserGroupUpdate() time.Time {
	return lastUserGroupTableUpdate
}

func UpdateGroupByID(groupID uint, name, description string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var group Group

		err := tx.Where("id != ? AND name = ?", groupID, name).First(&group).Error
		if err == nil {
			return ErrAlreadyExists
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("failed to check existing group: %w", err)
		}

		result := tx.Model(&Group{}).Where("id = ?", groupID).
			Updates(Group{Name: name, Description: description})
		if result.Error != nil {
			return fmt.Errorf("failed to update group: %w", result.Error)
		}

		return nil
	})
}

// GroupMemberWithUsername is only used for queries
type GroupMemberWithUsername struct {
	UserID    uint
	Username  string
	Role      string
	RealmName string
}

type GroupInvitation struct {
	ID          uint `gorm:"primaryKey"`
	GroupID     uint
	UserID      uint
	Role        string
	InvitedByID uint `gorm:"not null;default:0"`

	Username          string `gorm:"->;-:migration"`
	InvitedByUsername string `gorm:"->;-:migration"`
	RealmName         string `gorm:"->;-:migration"`
	GroupName         string `gorm:"->;-:migration"`
	GroupDescription  string `gorm:"->;-:migration"`
}

func initGroups() error {
	return db.AutoMigrate(&Group{}, &UserGroup{}, &GroupInvitation{})
}

func CreateGroup(name, description string, userID uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var group Group
		if err := tx.Where(&Group{Name: name}).First(&group).Error; err == nil {
			return ErrAlreadyExists
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("failed to check existing group: %w", err)
		}

		group = Group{
			Name:        name,
			Description: description,
		}
		if err := tx.Create(&group).Error; err != nil {
			return fmt.Errorf("failed to create group: %w", err)
		}

		userGroup := UserGroup{
			UserID:  userID,
			GroupID: group.ID,
			Role:    "owner",
		}
		if err := tx.Create(&userGroup).Error; err != nil {
			return fmt.Errorf("failed to add user to group: %w", err)
		}

		return nil
	})
}

func GetGroupsByUserID(userID uint) ([]Group, error) {
	var groups []Group

	err := db.Table("groups").
		Select("groups.*, user_groups.role as role").
		Joins("JOIN user_groups ON user_groups.group_id = groups.id").
		Where("user_groups.user_id = ?", userID).
		Find(&groups).Error
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve groups by user ID: %w", err)
	}

	return groups, nil
}

func DeleteGroup(groupID uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := lockGroupTransaction(tx, groupID); err != nil {
			return err
		}

		// Refuse if the group still has VMs or nets, also those covered only
		// by the admin's row
		used, _, err := getUsedAndMaxResourcesForGroupID(tx, groupID)
		if err != nil {
			return fmt.Errorf("failed to get group resources: %w", err)
		}

		if used.Cores > 0 || used.RAM > 0 || used.Disk > 0 || used.Nets > 0 {
			return ErrResourcesInUse
		}

		// Delete all invitations for the group
		if err := tx.Delete(&GroupInvitation{}, "group_id = ?", groupID).Error; err != nil {
			return fmt.Errorf("failed to delete group invitations: %w", err)
		}

		// Remove every user from the group
		if err := tx.Delete(&UserGroup{}, "group_id = ?", groupID).Error; err != nil {
			return fmt.Errorf("failed to delete user-group associations: %w", err)
		}

		// Find all group resources and return them to users
		var resources []GroupResource

		err = tx.Model(&GroupResource{}).
			Where("group_id = ?", groupID).
			Find(&resources).Error
		if err != nil {
			return fmt.Errorf("failed to retrieve group resources: %w", err)
		}

		// Every row is deleted. The admin's row (the net given to the
		// group) goes back to nobody
		for _, r := range resources {
			err = revokeGroupResourcesTransaction(tx, groupID, r.UserID)
			if err != nil {
				return fmt.Errorf("failed to return resources to user: %w", err)
			}
		}

		// Delete the group
		result := tx.Delete(&Group{}, groupID)
		if result.Error != nil {
			return fmt.Errorf("failed to delete group: %w", result.Error)
		}

		return nil
	})
}

func GetGroupByID(groupID uint) (*Group, error) {
	var group Group

	err := db.First(&group, groupID).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("failed to retrieve group by ID: %w", err)
	}

	return &group, nil
}

func GetUserRoleInGroup(userID, groupID uint) (string, error) {
	var userGroup UserGroup

	err := db.First(&userGroup, "user_id = ? AND group_id = ?", userID, groupID).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrNotFound
		}

		return "", fmt.Errorf("failed to retrieve user role in group: %w", err)
	}

	return userGroup.Role, nil
}

func GetGroupMembers(groupID uint) ([]GroupMemberWithUsername, error) {
	var members []GroupMemberWithUsername

	err := db.Table("user_groups").
		Joins("JOIN users ON users.id = user_groups.user_id").
		Joins("JOIN realms ON users.realm_id = realms.id").
		Where("user_groups.group_id = ?", groupID).
		Select("users.id as user_id, users.username, user_groups.role, realms.name as realm_name").
		Scan(&members).Error
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve group members: %w", err)
	}

	return members, nil
}

// GetGroupsWithInvitationByUserID is used to get pending invitations for a
// user along with group details
func GetGroupsWithInvitationByUserID(userID uint) ([]GroupInvitation, error) {
	var invitations []GroupInvitation

	err := db.Table("group_invitations as gi").
		Joins("JOIN groups ON groups.id = gi.group_id JOIN users ON users.id = gi.user_id").
		Joins("JOIN users AS inviters ON inviters.id = gi.invited_by_id").
		Select("gi.id, gi.group_id, groups.name as group_name, groups.description as group_description, gi.role, users.username as username, gi.invited_by_id, inviters.username as invited_by_username").
		Where("gi.user_id = ?", userID).
		Scan(&invitations).Error
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve group invitations: %w", err)
	}

	return invitations, nil
}

func DeclineGroupInvitation(invitationID, userID uint) error {
	result := db.Where("user_id = ? AND id = ?", userID, invitationID).
		Delete(&GroupInvitation{})
	if result.Error != nil {
		return fmt.Errorf("failed to decline invitation: %w", result.Error)
	}

	// No pending invitation of this user with this id
	if result.RowsAffected == 0 {
		return ErrNotFound
	}

	return nil
}

func AcceptGroupInvitation(invitationID, userID uint) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		var invitation GroupInvitation

		err := tx.Where("user_id = ? AND id = ?", userID, invitationID).First(&invitation).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}

			return fmt.Errorf("failed to find invitation: %w", err)
		}

		err = lockGroupTransaction(tx, invitation.GroupID)
		if err != nil {
			return err
		}

		// The invitation was read before the lock: it may have been accepted
		// or revoked in the meantime
		result := tx.Where("id = ?", invitation.ID).Delete(&GroupInvitation{})
		if result.Error != nil {
			return fmt.Errorf("failed to delete invitation: %w", result.Error)
		}

		if result.RowsAffected != 1 {
			return ErrNotFound
		}

		userGroup := UserGroup{
			UserID:  userID,
			GroupID: invitation.GroupID,
			Role:    invitation.Role,
		}

		err = tx.Create(&userGroup).Error
		if err != nil {
			return fmt.Errorf("failed to add user to group: %w", err)
		}

		// A group with more than one member gets one net from the admin.
		// If the admin row does not exist we create it with that net. If it
		// exists and the group just went from one member to two, we add the
		// net that RemoveUserFromGroup took back when the group went to one
		var numberOfMembers int64

		err = tx.Model(&UserGroup{}).
			Where("group_id = ?", invitation.GroupID).
			Count(&numberOfMembers).Error
		if err != nil {
			return fmt.Errorf("failed to count group members: %w", err)
		}

		if numberOfMembers < 2 {
			return nil
		}

		adminID, err := getAdminIDTransaction(tx)
		if err != nil {
			return fmt.Errorf("failed to get admin user ID: %w", err)
		}

		var adminResource GroupResource

		err = tx.Where(&GroupResource{GroupID: invitation.GroupID, UserID: adminID}).
			First(&adminResource).Error

		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			res := GroupResource{
				GroupID: invitation.GroupID,
				UserID:  adminID,
				ResourcesWithNets: ResourcesWithNets{
					Nets: 1, // Allocate 1 net from admin to the group by default
				},
			}
			if err := tx.Create(&res).Error; err != nil {
				return fmt.Errorf("failed to allocate default resources to group: %w", err)
			}
		case err != nil:
			return fmt.Errorf("failed to check admin group resource: %w", err)
		case numberOfMembers == 2:
			adminResource.Nets++

			err = tx.Save(&adminResource).Error
			if err != nil {
				return fmt.Errorf("failed to add net to admin group resource: %w", err)
			}
		}

		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrNotFound
		}

		return fmt.Errorf("failed to accept invitation: %w", err)
	}

	return nil
}

// GetPendingGroupInvitationsByGroupID is used to get pending invitations for
// a group along with user details
func GetPendingGroupInvitationsByGroupID(groupID uint) ([]GroupInvitation, error) {
	var invitations []GroupInvitation

	err := db.Table("group_invitations as gi").
		Joins("JOIN users ON users.id = gi.user_id").
		Joins("JOIN realms ON users.realm_id = realms.id").
		Joins("JOIN users AS inviters ON inviters.id = gi.invited_by_id").
		Select("gi.id, gi.group_id, users.username as username, gi.role, realms.name as realm_name, gi.invited_by_id, inviters.username as invited_by_username").
		Where("gi.group_id = ?", groupID).
		Scan(&invitations).Error
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve group invitations: %w", err)
	}

	return invitations, nil
}

func InviteUserToGroup(userID, groupID, invitedByID uint, role string) error {
	invitation := GroupInvitation{
		UserID:      userID,
		GroupID:     groupID,
		Role:        role,
		InvitedByID: invitedByID,
	}

	err := db.Transaction(func(tx *gorm.DB) error {
		// The lock makes parallel invites for the same group wait, so the
		// count below sees the invitation of the one that came first
		err := lockGroupTransaction(tx, groupID)
		if err != nil {
			return err
		}

		// The role is read under the lock, so a removal of the author cannot
		// happen between this check and the insert
		var author UserGroup

		err = tx.Where("user_id = ? AND group_id = ?", invitedByID, groupID).First(&author).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrForbidden
			}

			return fmt.Errorf("failed to get role of the author: %w", err)
		}

		// An owner invites members and admins, an admin invites only members
		if author.Role != "owner" && (author.Role != "admin" || role != "member") {
			return ErrForbidden
		}

		var count int64

		err = tx.Model(&GroupInvitation{}).Where("user_id = ? AND group_id = ?", userID, groupID).Count(&count).Error
		if err != nil {
			return fmt.Errorf("failed to check existing invitations: %w", err)
		}

		if count > 0 {
			return ErrAlreadyExists
		}

		err = tx.Create(&invitation).Error
		if err != nil {
			return fmt.Errorf("failed to create group invitation: %w", err)
		}

		return nil
	})

	return err
}

// RevokeGroupInvitationToUser deletes a pending invitation of the group. When
// sentByID is not zero, only an invitation sent by that user is deleted. Zero
// means any author.
func RevokeGroupInvitationToUser(inviteID, groupID, sentByID uint) error {
	query := db.Where("id = ? AND group_id = ?", inviteID, groupID)
	if sentByID != 0 {
		query = query.Where("invited_by_id = ?", sentByID)
	}

	result := query.Delete(&GroupInvitation{})
	if result.Error != nil {
		return fmt.Errorf("failed to revoke group invitation: %w", result.Error)
	}

	if result.RowsAffected == 0 {
		return ErrNotFound
	}

	return nil
}

func RemoveUserFromGroup(userID, groupID uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		err := lockGroupTransaction(tx, groupID)
		if err != nil {
			return err
		}

		adminID, err := getAdminIDTransaction(tx)
		if err != nil {
			return fmt.Errorf("failed to get admin user ID: %w", err)
		}

		// The admin row belongs to the group, not to the admin as a member
		if userID != adminID {
			err = revokeGroupResourcesTransaction(tx, groupID, userID)
			if err != nil {
				return fmt.Errorf("failed to revoke group resources: %w", err)
			}
		}

		result := tx.Where("user_id = ? AND group_id = ?", userID, groupID).
			Delete(&UserGroup{})
		if result.Error != nil {
			return fmt.Errorf("failed to remove user from group: %w", result.Error)
		}

		if result.RowsAffected == 0 {
			return ErrNotFound
		}

		// A pending invitation left over would let the user join again, and
		// one sent by the user would stay in the name of a former member. Both
		// go, for this group only
		err = tx.Where("(user_id = ? OR invited_by_id = ?) AND group_id = ?", userID, userID, groupID).
			Delete(&GroupInvitation{}).Error
		if err != nil {
			return fmt.Errorf("failed to delete pending invitations: %w", err)
		}

		// If the members are now 1 and there is an admin group resource,
		// we remove the extra net.
		var count int64

		err = tx.Model(&UserGroup{}).
			Where("group_id = ?", groupID).
			Count(&count).Error
		if err != nil {
			return fmt.Errorf("failed to count group members: %w", err)
		}

		if count != 1 {
			return nil
		}

		var adminResource GroupResource

		err = tx.Where(&GroupResource{GroupID: groupID, UserID: adminID}).
			First(&adminResource).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				// if there is no admin resource, nothing to do
				return nil
			}

			return fmt.Errorf("failed to check admin group resource: %w", err)
		}

		// Admin resource exists
		if adminResource.Nets == 0 {
			// if there is no net assigned to the admin resource, nothing to do
			// this could be the case if the groups was created in the v0.1.* versions
			// where we didn't assign a net to the admin resource by default
			return nil
		}

		// We have an admin resource with nets assigned, we need to remove one
		// net, unless the group is using it
		used, limits, err := getUsedAndMaxResourcesForGroupID(tx, groupID)
		if err != nil {
			return fmt.Errorf("failed to get group resources: %w", err)
		}

		if used.Nets >= limits.Nets {
			return ErrResourcesInUse
		}

		adminResource.Nets--

		err = tx.Save(&adminResource).Error
		if err != nil {
			return fmt.Errorf("failed to remove admin group resource: %w", err)
		}

		return nil
	})
}

func DoesUserBelongToGroup(userID, groupID uint) (bool, error) {
	var count int64

	err := db.Model(&UserGroup{}).Where("user_id = ? AND group_id = ?", userID, groupID).Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("failed to check user membership in group: %w", err)
	}

	return count > 0, nil
}

func CountGroupMembers(groupID uint) (int64, error) {
	var count int64

	err := db.Model(&UserGroup{}).Where("group_id = ?", groupID).Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count group members: %w", err)
	}

	return count, nil
}

func CountGroupsOwnedByUserID(userID uint) (int64, error) {
	var count int64

	err := db.Model(&UserGroup{}).Where("user_id = ? AND role = ?", userID, "owner").Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count groups owned by user: %w", err)
	}

	return count, nil
}

func CountPendingInvitationsSentByUserID(userID uint) (int64, error) {
	var count int64

	err := db.Model(&GroupInvitation{}).Where("invited_by_id = ?", userID).Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count pending invitations sent by user: %w", err)
	}

	return count, nil
}

func GetUserIDsByGroupID(groupID uint) ([]uint, error) {
	var userIDs []uint

	err := db.Model(&UserGroup{}).Where("group_id = ?", groupID).Pluck("user_id", &userIDs).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get user IDs by group ID: %w", err)
	}

	return userIDs, nil
}

// ResourcesWithNets encodes resource limits
type ResourcesWithNets struct {
	Cores uint `gorm:"not null"`
	RAM   uint `gorm:"not null"`
	Disk  uint `gorm:"not null"`
	Nets  uint `gorm:"not null"`
}

// FreeResourcesWithNets is used to represent the free resources. Is almost
// the same as ResourcesWithNets but with int instead of uint to be able to
// represent negative values when the used resources are more than the assigned
// ones
type FreeResourcesWithNets struct {
	Cores int `gorm:"not null"`
	RAM   int `gorm:"not null"`
	Disk  int `gorm:"not null"`
	Nets  int `gorm:"not null"`
}

// GroupResource encodes the resources for a particular group. Admins can
// assign resources to a group. We have model this as the admin user assigning
// some of their own resources to the group. As the admin does not have
// resources, we need to check to avoid reassigning them to it when revoking
// group resources.
type GroupResource struct {
	ResourcesWithNets

	GroupID  uint   `gorm:"primaryKey"`
	UserID   uint   `gorm:"primaryKey"`
	Username string `gorm:"->;-:migration"`
}

func initGroupResources() error {
	return db.AutoMigrate(&GroupResource{})
}

func GetGroupResourceLimits(groupID uint) (ResourcesWithNets, error) {
	var res ResourcesWithNets

	err := db.Model(&GroupResource{}).
		Where("group_id = ?", groupID).
		Select("SUM(cores) as cores, SUM(ram) as ram, SUM(disk) as disk, SUM(nets) as nets").
		Scan(&res).Error
	if err != nil {
		return ResourcesWithNets{}, fmt.Errorf("failed to query group resource limits: %w", err)
	}

	return res, nil
}

func GetGroupResourcesByGroupID(groupID uint) ([]GroupResource, error) {
	var resources []GroupResource

	err := db.Table("group_resources as gr").
		Joins("JOIN users ON users.id = gr.user_id").
		Select("gr.group_id, gr.user_id, gr.cores, gr.ram, gr.disk, gr.nets, users.username as username").
		Where("gr.group_id = ?", groupID).
		Scan(&resources).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get group resources by group ID: %w", err)
	}

	return resources, nil
}

func getFreeResourcesForUserIDTransaction(tx *gorm.DB, userID uint) (FreeResourcesWithNets, error) {
	var used ResourcesWithNets

	err := tx.Model(&VM{}).
		Select("SUM(cores) as cores, SUM(ram) as ram, SUM(disk) as disk").
		Where(&VM{OwnerID: userID, OwnerType: "User"}).Scan(&used).Error
	if err != nil {
		return FreeResourcesWithNets{}, fmt.Errorf("failed to get user VM resources: %w", err)
	}

	var usedNets int64

	err = tx.Model(&Net{}).
		Where(&Net{OwnerID: userID, OwnerType: "User"}).
		Count(&usedNets).Error
	if err != nil {
		return FreeResourcesWithNets{}, fmt.Errorf("failed to get user Net resources: %w", err)
	}

	used.Nets = uint(usedNets)

	var u User

	err = tx.First(&u, userID).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return FreeResourcesWithNets{}, ErrNotFound
		}

		return FreeResourcesWithNets{}, fmt.Errorf("failed to get user: %w", err)
	}

	return FreeResourcesWithNets{
		Cores: int(u.MaxCores) - int(used.Cores),
		RAM:   int(u.MaxRAM) - int(used.RAM),
		Disk:  int(u.MaxDisk) - int(used.Disk),
		Nets:  int(u.MaxNets) - int(used.Nets),
	}, nil
}

func SetGroupResourcesByAdmin(groupID, cores, ram, disk, nets uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		err := lockGroupTransaction(tx, groupID)
		if err != nil {
			return err
		}

		var groupResource GroupResource

		adminID, err := getAdminIDTransaction(tx)
		if err != nil {
			return fmt.Errorf("failed to get admin user ID: %w", err)
		}

		err = tx.Where(&GroupResource{GroupID: groupID, UserID: adminID}).
			First(&groupResource).Error
		if err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("failed to check existing group resource by admin: %w", err)
			}

			groupResource = GroupResource{
				GroupID: groupID,
				UserID:  adminID,
			}
		}

		groupResource.Cores = cores
		groupResource.RAM = ram
		groupResource.Disk = disk
		groupResource.Nets = nets

		err = tx.Save(&groupResource).Error
		if err != nil {
			return fmt.Errorf("failed to create group resource by admin: %w", err)
		}

		return nil
	})
}

func SetGroupResourcesByUserID(groupID, userID uint, newResources ResourcesWithNets) error {
	return db.Transaction(func(tx *gorm.DB) error {
		err := lockGroupTransaction(tx, groupID)
		if err != nil {
			return err
		}

		adminID, err := getAdminIDTransaction(tx)
		if err != nil {
			return fmt.Errorf("failed to get admin user ID: %w", err)
		}

		// We have SetGroupResourceByAdmin for this
		if userID == adminID {
			return nil
		}

		var currentResources GroupResource

		err = tx.Where(&GroupResource{GroupID: groupID, UserID: userID}).First(&currentResources).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("failed to find group resource: %w", err)
		}

		usedInGroup, maxResourceAvailableInGroup, err := getUsedAndMaxResourcesForGroupID(tx, groupID)
		if err != nil {
			return fmt.Errorf("failed to get group resources: %w", err)
		}

		diffCores := int(newResources.Cores - currentResources.Cores)
		diffRAM := int(newResources.RAM - currentResources.RAM)
		diffDisk := int(newResources.Disk - currentResources.Disk)
		diffNets := int(newResources.Nets - currentResources.Nets)

		// check if we can revoke the resources
		if int(maxResourceAvailableInGroup.Cores)+diffCores < int(usedInGroup.Cores) ||
			int(maxResourceAvailableInGroup.RAM)+diffRAM < int(usedInGroup.RAM) ||
			int(maxResourceAvailableInGroup.Disk)+diffDisk < int(usedInGroup.Disk) ||
			int(maxResourceAvailableInGroup.Nets)+diffNets < int(usedInGroup.Nets) {
			return ErrResourcesInUse
		}

		// check if we have the resources to assign
		availableResources, err := getFreeResourcesForUserIDTransaction(tx, userID)
		if err != nil {
			return fmt.Errorf("failed to get available resources for user: %w", err)
		}

		if diffCores > availableResources.Cores ||
			diffRAM > availableResources.RAM ||
			diffDisk > availableResources.Disk ||
			diffNets > availableResources.Nets {
			return ErrInsufficientResources
		}

		// we have the resources, we can assign/revoke them. proceeding...

		currentResources.Cores = newResources.Cores
		currentResources.RAM = newResources.RAM
		currentResources.Disk = newResources.Disk
		currentResources.Nets = newResources.Nets

		// In case it's the first time and currentResources is empty
		currentResources.GroupID = groupID
		currentResources.UserID = userID

		err = tx.Save(&currentResources).Error
		if err != nil {
			return fmt.Errorf("failed to save group resource: %w", err)
		}

		err = tx.Model(&User{Model: gorm.Model{ID: userID}}).
			UpdateColumns(map[string]interface{}{
				"max_cores": gorm.Expr("max_cores - ?", diffCores),
				"max_ram":   gorm.Expr("max_ram - ?", diffRAM),
				"max_disk":  gorm.Expr("max_disk - ?", diffDisk),
				"max_nets":  gorm.Expr("max_nets - ?", diffNets),
			}).Error
		if err != nil {
			return fmt.Errorf("failed to update user limits: %w", err)
		}

		return nil
	})
}

// lockGroupTransaction locks the row of the group until the end of tx, so
// transactions that give back or change donations of the same group run one
// after the other and never refund the same donation twice. It returns
// ErrNotFound if the group does not exist (for example it was just deleted).
func lockGroupTransaction(tx *gorm.DB, groupID uint) error {
	err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		First(&Group{}, groupID).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}

		return fmt.Errorf("failed to lock group: %w", err)
	}

	return nil
}

func revokeGroupResourcesTransaction(tx *gorm.DB, groupID, userID uint) error {
	adminID, err := getAdminIDTransaction(tx)
	if err != nil {
		return fmt.Errorf("failed to get admin user ID: %w", err)
	}

	if userID == adminID {
		// Admin user, no resources to revoke
		return tx.Delete(&GroupResource{GroupID: groupID, UserID: userID}).Error
	}

	var currentResources GroupResource

	err = tx.Where(&GroupResource{GroupID: groupID, UserID: userID}).First(&currentResources).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// No resources to revoke
			return nil
		}

		return fmt.Errorf("failed to find group resource: %w", err)
	}

	usedInGroup, maxResourceAvailableInGroup, err := getUsedAndMaxResourcesForGroupID(tx, groupID)
	if err != nil {
		return fmt.Errorf("failed to get group resources: %w", err)
	}

	if int(maxResourceAvailableInGroup.Cores-currentResources.Cores) < int(usedInGroup.Cores) ||
		int(maxResourceAvailableInGroup.RAM-currentResources.RAM) < int(usedInGroup.RAM) ||
		int(maxResourceAvailableInGroup.Disk-currentResources.Disk) < int(usedInGroup.Disk) ||
		int(maxResourceAvailableInGroup.Nets-currentResources.Nets) < int(usedInGroup.Nets) {
		return ErrResourcesInUse
	}

	err = tx.Delete(&currentResources).Error
	if err != nil {
		return fmt.Errorf("failed to delete group resource: %w", err)
	}

	err = tx.Model(&User{Model: gorm.Model{ID: userID}}).
		UpdateColumns(map[string]interface{}{
			"max_cores": gorm.Expr("max_cores + ?", currentResources.Cores),
			"max_ram":   gorm.Expr("max_ram + ?", currentResources.RAM),
			"max_disk":  gorm.Expr("max_disk + ?", currentResources.Disk),
			"max_nets":  gorm.Expr("max_nets + ?", currentResources.Nets),
		}).Error
	if err != nil {
		return fmt.Errorf("failed to update user limits: %w", err)
	}

	return nil
}

func getUsedAndMaxResourcesForGroupID(tx *gorm.DB, groupID uint) (usedResources ResourcesWithNets, maxResources ResourcesWithNets, err error) {
	err = tx.Model(&VM{}).
		Select("SUM(cores) as cores, SUM(ram) as ram, SUM(disk) as disk").
		Where(&VM{OwnerID: groupID, OwnerType: "Group"}).Scan(&usedResources).Error
	if err != nil {
		return ResourcesWithNets{}, ResourcesWithNets{}, fmt.Errorf("failed to get group VM resources: %w", err)
	}

	var usedNets int64

	err = tx.Model(&Net{}).
		Where(&Net{OwnerID: groupID, OwnerType: "Group"}).
		Count(&usedNets).Error
	if err != nil {
		return ResourcesWithNets{}, ResourcesWithNets{}, fmt.Errorf("failed to get group net resources: %w", err)
	}

	usedResources.Nets = uint(usedNets)

	err = tx.Model(&GroupResource{}).
		Where("group_id = ?", groupID).
		Select("SUM(cores) as cores, SUM(ram) as ram, SUM(disk) as disk, SUM(nets) as nets").
		Scan(&maxResources).Error
	if err != nil {
		return ResourcesWithNets{}, ResourcesWithNets{}, fmt.Errorf("failed to get group max resources: %w", err)
	}

	return usedResources, maxResources, nil
}

func getFreeResourcesForGroupIDTransaction(tx *gorm.DB, groupID uint) (FreeResourcesWithNets, error) {
	usedResources, maxResources, err := getUsedAndMaxResourcesForGroupID(tx, groupID)
	if err != nil {
		return FreeResourcesWithNets{}, err
	}

	freeResources := FreeResourcesWithNets{
		Cores: int(maxResources.Cores) - int(usedResources.Cores),
		RAM:   int(maxResources.RAM) - int(usedResources.RAM),
		Disk:  int(maxResources.Disk) - int(usedResources.Disk),
		Nets:  int(maxResources.Nets) - int(usedResources.Nets),
	}

	return freeResources, nil
}

func GetAllGroups() ([]Group, error) {
	var groups []Group

	err := db.Find(&groups).Error
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve all groups: %w", err)
	}

	return groups, nil
}

func GetUserGroupResourcesByUserID(userID uint) (ResourcesWithNets, error) {
	var res ResourcesWithNets

	err := db.Model(&GroupResource{}).
		Where(&GroupResource{UserID: userID}).
		Select("SUM(cores) as cores, SUM(ram) as ram, SUM(disk) as disk, SUM(nets) as nets").
		Scan(&res).Error
	if err != nil {
		return ResourcesWithNets{}, fmt.Errorf("failed to get user group resources by user ID: %w", err)
	}

	return res, nil
}

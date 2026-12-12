package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"samuelemusiani/sasso/server/db"
	"samuelemusiani/sasso/server/notify"
)

type returnGroup struct {
	ID          uint   `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`

	Role string `json:"role,omitempty"` //exhaustruct:optional

	Members   []returnGroupMember `json:"members,omitempty"`   //exhaustruct:optional
	Resources []returnResource    `json:"resources,omitempty"` //exhaustruct:optional
}

type returnGroupMember struct {
	UserID    uint   `json:"user_id"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	RealmName string `json:"realm_name"`
}

type returnResource struct {
	UserID   uint   `json:"user_id"`
	Username string `json:"username"`
	Cores    uint   `json:"cores"`
	RAM      uint   `json:"ram"`
	Disk     uint   `json:"disk"`
	Nets     uint   `json:"nets"`
}

func listUserGroups(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	groups, err := db.GetGroupsByUserID(userID)
	if err != nil {
		http.Error(w, "Failed to retrieve groups", http.StatusInternalServerError)

		return
	}

	returnGroups := make([]returnGroup, 0, len(groups))
	for _, group := range groups {
		returnGroups = append(returnGroups, returnGroup{
			ID:          group.ID,
			Name:        group.Name,
			Description: group.Description,
			Role:        group.Role,
		})
	}

	if err := json.NewEncoder(w).Encode(returnGroups); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)

		return
	}
}

var groupNameRegex = regexp.MustCompile(`^[A-Za-z0-9 ._-]+$`)

type createGroupRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func createGroup(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	var req createGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	if req.Name == "" {
		http.Error(w, "Group name is required", http.StatusBadRequest)

		return
	}

	if len(req.Name) > 64 {
		http.Error(w, "Group name too long", http.StatusBadRequest)

		return
	}

	if !groupNameRegex.MatchString(req.Name) {
		http.Error(w, "Group name may contain only letters, digits, space, '.', '_' and '-'", http.StatusBadRequest)

		return
	}

	// Lock the user so parallel requests cannot all pass the count below
	m := getUserResourcesMutex(userID)

	m.Lock()
	defer m.Unlock()

	nGroups, err := db.CountGroupsOwnedByUserID(userID)
	if err != nil {
		logger.Error("failed to count groups for user", "user_id", userID, "error", err)
		http.Error(w, "Failed to count groups for user", http.StatusInternalServerError)

		return
	}

	if nGroups >= int64(limitsConfig.MaxGroupsPerUser) {
		http.Error(w, "Maximum number of groups reached for user", http.StatusBadRequest)

		return
	}

	if err := db.CreateGroup(req.Name, req.Description, userID); err != nil {
		if errors.Is(err, db.ErrAlreadyExists) {
			http.Error(w, "Group name already exists", http.StatusConflict)

			return
		}

		http.Error(w, "Failed to create group", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusCreated)
}

func deleteGroup(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	userRole := mustGetUserRoleInGroupFromContext(r)

	if userRole != "owner" {
		http.Error(w, "Only group owners can delete the group", http.StatusForbidden)

		return
	}

	c, err := db.CountGroupVMs(group.ID)
	if err != nil {
		http.Error(w, "Failed to check group VMs", http.StatusInternalServerError)

		return
	}

	if c > 0 {
		http.Error(w, "Cannot delete group: group has active VMs", http.StatusConflict)

		return
	}

	cn, err := db.CountNetsByGroupID(group.ID)
	if err != nil {
		http.Error(w, "Failed to check group networks", http.StatusInternalServerError)

		return
	}

	if cn > 0 {
		http.Error(w, "Cannot delete group: group has active networks", http.StatusConflict)

		return
	}

	if err := db.DeleteGroup(group.ID); err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			http.Error(w, "Group not found", http.StatusNotFound)

			return
		case errors.Is(err, db.ErrResourcesInUse):
			http.Error(w, "Cannot delete group: resources are currently in use", http.StatusConflict)

			return
		}

		http.Error(w, "Failed to delete group", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func getGroup(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	returnGroup := returnGroup{
		ID:          group.ID,
		Name:        group.Name,
		Description: group.Description,
	}

	members, err := db.GetGroupMembers(group.ID)
	if err != nil {
		http.Error(w, "Failed to retrieve group members", http.StatusInternalServerError)

		return
	}

	returnGroup.Members = make([]returnGroupMember, 0, len(members))
	for _, member := range members {
		returnGroup.Members = append(returnGroup.Members, returnGroupMember{
			UserID:    member.UserID,
			Username:  member.Username,
			Role:      member.Role,
			RealmName: member.RealmName,
		})
	}

	resources, err := db.GetGroupResourcesByGroupID(group.ID)
	if err != nil {
		http.Error(w, "Failed to retrieve group resources", http.StatusInternalServerError)

		return
	}

	returnGroup.Resources = make([]returnResource, 0, len(resources))
	for _, res := range resources {
		returnGroup.Resources = append(returnGroup.Resources, returnResource{
			UserID:   res.UserID,
			Username: res.Username,
			Cores:    res.Cores,
			RAM:      res.RAM, Disk: res.Disk,
			Nets: res.Nets,
		})
	}

	if err := json.NewEncoder(w).Encode(returnGroup); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)

		return
	}
}

type returnGroupInvitation struct {
	ID               uint   `json:"id"`
	GroupID          uint   `json:"group_id"`
	UserID           uint   `json:"user_id"`
	Role             string `json:"role"`
	Username         string `json:"username"`
	RealmName        string `json:"realm_name"`
	GroupName        string `json:"group_name"`
	GroupDescription string `json:"group_description"`
	InvitedByID      uint   `json:"invited_by_id"`
	InvitedBy        string `json:"invited_by"`
}

func listGroupInvitations(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	invitations, err := db.GetGroupsWithInvitationByUserID(userID)
	if err != nil {
		http.Error(w, "Failed to retrieve invitations", http.StatusInternalServerError)

		return
	}

	returnInvitations := make([]returnGroupInvitation, 0, len(invitations))
	for _, inv := range invitations {
		returnInvitations = append(returnInvitations, returnGroupInvitation{
			ID:               inv.ID,
			GroupID:          inv.GroupID,
			UserID:           inv.UserID,
			Role:             inv.Role,
			Username:         inv.Username,
			RealmName:        "",
			GroupName:        inv.GroupName,
			GroupDescription: inv.GroupDescription,
			InvitedByID:      inv.InvitedByID,
			InvitedBy:        inv.InvitedByUsername,
		})
	}

	if err := json.NewEncoder(w).Encode(returnInvitations); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)

		return
	}
}

type manageInvitationsRequest struct {
	Action string `json:"action"` // "accept" or "decline"
}

func manageInvitation(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)
	sInvitationID := chi.URLParam(r, "inviteid")

	invitationID, err := strconv.ParseUint(sInvitationID, 10, 32)
	if err != nil {
		http.Error(w, "Invalid invitation ID", http.StatusBadRequest)

		return
	}

	var req manageInvitationsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	if req.Action != "accept" && req.Action != "decline" {
		http.Error(w, "Invalid invitation ID or action", http.StatusBadRequest)

		return
	}

	switch req.Action {
	case "accept":
		if err := db.AcceptGroupInvitation(uint(invitationID), userID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				http.Error(w, "Invitation not found", http.StatusNotFound)

				return
			}

			http.Error(w, "Failed to accept invitation", http.StatusInternalServerError)

			return
		}
	case "decline":
		if err := db.DeclineGroupInvitation(uint(invitationID), userID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				http.Error(w, "Invitation not found", http.StatusNotFound)

				return
			}

			http.Error(w, "Failed to decline invitation", http.StatusInternalServerError)

			return
		}
	default:
		http.Error(w, "Invalid action", http.StatusBadRequest)
	}
}

func getGroupPendingInvitations(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)

	invitations, err := db.GetPendingGroupInvitationsByGroupID(group.ID)
	if err != nil {
		http.Error(w, "Failed to retrieve invitations", http.StatusInternalServerError)

		return
	}

	returnInvitations := make([]returnGroupInvitation, 0, len(invitations))
	for _, inv := range invitations {
		returnInvitations = append(returnInvitations, returnGroupInvitation{
			ID:               inv.ID,
			GroupID:          inv.GroupID,
			UserID:           inv.UserID,
			Role:             inv.Role,
			Username:         inv.Username,
			RealmName:        inv.RealmName,
			GroupName:        inv.GroupName,
			GroupDescription: inv.GroupDescription,
			InvitedByID:      inv.InvitedByID,
			InvitedBy:        inv.InvitedByUsername,
		})
	}

	if err := json.NewEncoder(w).Encode(returnInvitations); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)

		return
	}
}

type requestInviteUser struct {
	Username string `json:"username"`
	Role     string `json:"role"` // "member" or "admin"
}

func inviteUserToGroup(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	userID := mustGetUserIDFromContext(r)
	userRole := mustGetUserRoleInGroupFromContext(r)

	var req requestInviteUser
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	if req.Username == "" || (req.Role != "member" && req.Role != "admin") {
		http.Error(w, "Invalid username or role", http.StatusBadRequest)

		return
	}

	if userRole != "owner" && userRole != "admin" {
		http.Error(w, "Only group owners and admins can invite users", http.StatusForbidden)

		return
	}

	if userRole == "admin" && req.Role != "member" {
		http.Error(w, "Group admins can only invite members", http.StatusForbidden)

		return
	}

	// As we support the same username in different realms, we need to dedice from
	// which realm we want to invite the user. In the request we can specify
	// the realm name by appending @realm to the username. If no realm is specified,
	// we use the same realm as the inviter.

	var (
		usernameToInvite string
		realmID          uint
	)

	splits := strings.Split(req.Username, "@")
	if len(splits) > 2 || slices.Contains(splits, "") {
		http.Error(w, "Invalid username", http.StatusBadRequest)

		return
	}

	if len(splits) < 2 {
		// The realm was not specified, we query the inviter's realm
		user, err := db.GetUserByID(userID)
		if err != nil {
			http.Error(w, "User who made the request was not found", http.StatusInternalServerError)

			return
		}

		usernameToInvite = splits[0]
		realmID = user.RealmID
	} else if len(splits) == 2 {
		realm, err := db.GetRealmByName(splits[1])
		if err != nil {
			http.Error(w, "Realm not found", http.StatusNotFound)

			return
		}

		usernameToInvite = splits[0]
		realmID = realm.ID
	}

	u, err := db.GetUserByUsernameAndRealmID(usernameToInvite, realmID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "User not found", http.StatusNotFound)

			return
		}

		http.Error(w, "Failed to retrieve user", http.StatusInternalServerError)

		return
	}

	belongs, err := db.DoesUserBelongToGroup(u.ID, group.ID)
	if err != nil {
		http.Error(w, "Failed to check user group membership", http.StatusInternalServerError)

		return
	}

	if belongs {
		http.Error(w, "User already in group", http.StatusConflict)

		return
	}

	// Lock the caller so parallel requests cannot all pass the count below
	m := getUserResourcesMutex(userID)

	m.Lock()
	defer m.Unlock()

	nInvitations, err := db.CountPendingInvitationsSentByUserID(userID)
	if err != nil {
		logger.Error("failed to count pending invitations sent by user", "user_id", userID, "error", err)
		http.Error(w, "Failed to count pending invitations", http.StatusInternalServerError)

		return
	}

	if nInvitations >= int64(limitsConfig.MaxPendingInvitationsPerUser) {
		http.Error(w, "Maximum number of pending invitations reached", http.StatusBadRequest)

		return
	}

	if err := db.InviteUserToGroup(u.ID, group.ID, userID, req.Role); err != nil {
		switch {
		case errors.Is(err, db.ErrAlreadyExists):
			http.Error(w, "User already invited", http.StatusConflict)
		case errors.Is(err, db.ErrForbidden):
			// The caller lost the role after the middleware read it
			http.Error(w, "Not allowed to invite users to this group", http.StatusForbidden)
		case errors.Is(err, db.ErrNotFound):
			// The group was deleted after the middleware loaded it
			http.Error(w, "Group not found", http.StatusNotFound)
		default:
			http.Error(w, "Failed to invite user", http.StatusInternalServerError)
		}

		return
	}

	err = notify.SendUserInvitation(u.ID, group.Name, req.Role)
	if err != nil {
		logger.Error("failed to send invitation notification", "error", err)
	}
}

func revokeGroupInvitation(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	sInviteID := chi.URLParam(r, "inviteid")

	inviteID, err := strconv.ParseUint(sInviteID, 10, 32)
	if err != nil {
		http.Error(w, "Invalid invitation ID", http.StatusBadRequest)

		return
	}

	userRole := mustGetUserRoleInGroupFromContext(r)
	if userRole != "owner" && userRole != "admin" {
		http.Error(w, "Only group owners and admins can revoke invitations", http.StatusForbidden)

		return
	}

	// An owner revokes any invitation of the group, an admin only their own
	var sentByID uint
	if userRole == "admin" {
		sentByID = mustGetUserIDFromContext(r)
	}

	if err := db.RevokeGroupInvitationToUser(uint(inviteID), group.ID, sentByID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "Invitation not found or already processed", http.StatusNotFound)

			return
		}

		http.Error(w, "Failed to revoke invitation", http.StatusInternalServerError)

		return
	}
}

func listGroupMembers(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)

	members, err := db.GetGroupMembers(group.ID)
	if err != nil {
		http.Error(w, "Failed to retrieve group members", http.StatusInternalServerError)

		return
	}

	returnMembers := make([]returnGroupMember, 0, len(members))
	for _, member := range members {
		returnMembers = append(returnMembers, returnGroupMember{
			UserID:    member.UserID,
			Username:  member.Username,
			Role:      member.Role,
			RealmName: member.RealmName,
		})
	}

	if err := json.NewEncoder(w).Encode(returnMembers); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)

		return
	}
}

func leaveGroup(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	userID := mustGetUserIDFromContext(r)
	userRole := mustGetUserRoleInGroupFromContext(r)

	if userRole == "owner" {
		http.Error(w, "Group owners cannot leave the group. Transfer ownership or delete the group.", http.StatusConflict)

		return
	}

	m2 := getUserResourcesMutex(userID)

	m2.Lock()
	defer m2.Unlock()

	if err := db.RemoveUserFromGroup(userID, group.ID); err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			http.Error(w, "You are not a member of this group", http.StatusNotFound)

			return
		case errors.Is(err, db.ErrResourcesInUse):
			http.Error(w, "Cannot leave group: resources are currently in use", http.StatusConflict)

			return
		}

		http.Error(w, "Failed to leave group", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func removeUserFromGroup(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	userRole := mustGetUserRoleInGroupFromContext(r)

	if userRole != "owner" {
		http.Error(w, "Only group owners can remove members", http.StatusForbidden)

		return
	}

	sUserID := chi.URLParam(r, "userid")

	userID, err := strconv.ParseUint(sUserID, 10, 32)
	if err != nil {
		http.Error(w, "Invalid user ID", http.StatusBadRequest)

		return
	}

	// The caller is the only owner, a group must not lose it
	if uint(userID) == mustGetUserIDFromContext(r) {
		http.Error(w, "Group owners cannot leave the group. Transfer ownership or delete the group.", http.StatusConflict)

		return
	}

	m := getUserResourcesMutex(uint(userID))

	m.Lock()
	defer m.Unlock()

	if err := db.RemoveUserFromGroup(uint(userID), group.ID); err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			http.Error(w, "User is not a member of this group", http.StatusNotFound)

			return
		case errors.Is(err, db.ErrResourcesInUse):
			http.Error(w, "Cannot remove user: resources are currently in use", http.StatusConflict)

			return
		}

		http.Error(w, "Failed to remove user from group", http.StatusInternalServerError)

		return
	}

	err = notify.SendUserRemovalFromGroupNotification(uint(userID), group.Name)
	if err != nil {
		logger.Error("failed to send user removal notification", "error", err)
	}

	w.WriteHeader(http.StatusNoContent)
}

func getMyGroupMembership(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	userID := mustGetUserIDFromContext(r)

	role, err := db.GetUserRoleInGroup(userID, group.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "You are not a member of this group", http.StatusNotFound)

			return
		}

		http.Error(w, "Failed to retrieve user role in group", http.StatusInternalServerError)

		return
	}

	returnMember := returnGroupMember{
		UserID:    userID,
		Role:      role,
		Username:  "", // Username is not needed here
		RealmName: "", // RealmName is not needed here
	}

	if err := json.NewEncoder(w).Encode(returnMember); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)

		return
	}
}

type addGroupResourcesRequest struct {
	Cores uint `json:"cores"`
	RAM   uint `json:"ram"`
	Disk  uint `json:"disk"`
	Nets  uint `json:"nets"`
}

type returnGroupResources struct {
	MaxCores       uint `json:"max_cores"`
	MaxRAM         uint `json:"max_ram"`
	MaxDisk        uint `json:"max_disk"`
	MaxNets        uint `json:"max_nets"`
	AllocatedCores uint `json:"allocated_cores"`
	AllocatedRAM   uint `json:"allocated_ram"`
	AllocatedDisk  uint `json:"allocated_disk"`
	AllocatedNets  uint `json:"allocated_nets"`
	ActiveVMsCores uint `json:"active_vms_cores"`
	ActiveVMsRAM   uint `json:"active_vms_ram"`
	ActiveVMsDisk  uint `json:"active_vms_disk"`
}

func getGroupResources(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)

	var (
		gResources returnGroupResources
		err        error
	)

	maxResources, err := db.GetGroupResourceLimits(group.ID)
	if err != nil {
		logger.Error("failed to get group resource limits", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)

		return
	}

	gResources.MaxCores = maxResources.Cores
	gResources.MaxRAM = maxResources.RAM
	gResources.MaxDisk = maxResources.Disk
	gResources.MaxNets = maxResources.Nets

	allocatedResources, err := db.GetVMResourcesByGroupID(group.ID)
	if err != nil {
		logger.Error("failed to get VM resources by group ID", "error", err)
		http.Error(w, "Failed to get VM resources", http.StatusInternalServerError)

		return
	}

	gResources.AllocatedCores = allocatedResources.Cores
	gResources.AllocatedRAM = allocatedResources.RAM
	gResources.AllocatedDisk = allocatedResources.Disk

	gResources.AllocatedNets, err = db.CountNetsByGroupID(group.ID)
	if err != nil {
		logger.Error("failed to count nets by group ID", "error", err)
		http.Error(w, "Failed to get network resources", http.StatusInternalServerError)

		return
	}

	activeResources, err := db.GetResourcesActiveVMsByGroupID(group.ID)
	if err != nil {
		logger.Error("failed to get active VM resources by group ID", "error", err)
		http.Error(w, "Failed to get active VM resources", http.StatusInternalServerError)

		return
	}

	gResources.ActiveVMsCores = activeResources.Cores
	gResources.ActiveVMsRAM = activeResources.RAM
	gResources.ActiveVMsDisk = activeResources.Disk

	if err := json.NewEncoder(w).Encode(gResources); err != nil {
		logger.Error("failed to encode resources to JSON", "error", err)
		http.Error(w, "Failed to encode resources to JSON", http.StatusInternalServerError)

		return
	}
}

func adminListGroups(w http.ResponseWriter, _ *http.Request) {
	groups, err := db.GetAllGroups()
	if err != nil {
		http.Error(w, "Failed to retrieve groups", http.StatusInternalServerError)

		return
	}

	returnGroups := make([]returnGroup, 0, len(groups))
	for _, group := range groups {
		returnGroups = append(returnGroups, returnGroup{
			ID:          group.ID,
			Name:        group.Name,
			Description: group.Description,
		})
	}

	if err := json.NewEncoder(w).Encode(returnGroups); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)

		return
	}
}

func adminGetGroup(w http.ResponseWriter, r *http.Request) {
	groupids := chi.URLParam(r, "id")

	groupid, err := strconv.ParseUint(groupids, 10, 32)
	if err != nil {
		http.Error(w, "Invalid group ID", http.StatusBadRequest)

		return
	}

	group, err := db.GetGroupByID(uint(groupid))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "Group not found", http.StatusNotFound)

			return
		}

		http.Error(w, "Failed to retrieve group", http.StatusInternalServerError)

		return
	}

	ctx := r.Context()
	ctx = context.WithValue(ctx, groupKey, group)
	r = r.WithContext(ctx)
	getGroup(w, r)
}

func adminUpdateGroupResources(w http.ResponseWriter, r *http.Request) {
	groupids := chi.URLParam(r, "id")

	groupid, err := strconv.ParseUint(groupids, 10, 32)
	if err != nil {
		http.Error(w, "Invalid group ID", http.StatusBadRequest)

		return
	}

	var req addGroupResourcesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	err = db.SetGroupResourcesByAdmin(uint(groupid), req.Cores, req.RAM, req.Disk, req.Nets)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "Group not found", http.StatusNotFound)

			return
		}

		http.Error(w, "Failed to update group resources", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func updateGroup(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	userRole := mustGetUserRoleInGroupFromContext(r)

	if userRole != "owner" {
		http.Error(w, "Only group owners can update the group", http.StatusForbidden)

		return
	}

	var req createGroupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	if req.Name == "" {
		req.Name = group.Name
	}

	if len(req.Name) > 64 {
		http.Error(w, "Group name too long", http.StatusBadRequest)

		return
	}

	if !groupNameRegex.MatchString(req.Name) {
		http.Error(w, "Group name may contain only letters, digits, space, '.', '_' and '-'", http.StatusBadRequest)

		return
	}

	err := db.UpdateGroupByID(group.ID, req.Name, req.Description)
	if err != nil {
		if errors.Is(err, db.ErrAlreadyExists) {
			http.Error(w, "Group name already exists", http.StatusConflict)

			return
		}

		http.Error(w, "Failed to update group", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func setGroupResources(w http.ResponseWriter, r *http.Request) {
	group := mustGetGroupFromContext(r)
	userID := mustGetUserIDFromContext(r)

	var req addGroupResourcesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	if max(req.Cores, req.RAM, req.Disk, req.Nets) > math.MaxInt32 {
		http.Error(w, "Resource values must be at most 2147483647", http.StatusBadRequest)

		return
	}

	m := getUserResourcesMutex(userID)

	m.Lock()
	defer m.Unlock()

	err := db.SetGroupResourcesByUserID(group.ID, userID, db.ResourcesWithNets{
		Cores: req.Cores,
		RAM:   req.RAM,
		Disk:  req.Disk,
		Nets:  req.Nets,
	})
	if err != nil {
		switch {
		case errors.Is(err, db.ErrResourcesInUse):
			http.Error(w, "Cannot modify resources: resources are currently in use", http.StatusConflict)

			return
		case errors.Is(err, db.ErrInsufficientResources):
			http.Error(w, "Insufficient resources", http.StatusConflict)

			return
		case errors.Is(err, db.ErrNotFound):
			http.Error(w, "Group not found", http.StatusNotFound)

			return
		}

		http.Error(w, "Failed to modify resources from group member", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

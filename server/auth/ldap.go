package auth

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
	"samuelemusiani/sasso/server/db"
)

const ldapTimeout = 10 * time.Second

type ldapAuthenticator struct {
	ID         uint
	URL        string
	UserBaseDN string
	BindDN     string
	Password   string

	LoginFilter       string
	MaintainerGroupDN string
	AdminGroupDN      string

	MailAttribute     string
	UsernameAttribute string
}

func (a *ldapAuthenticator) Login(username, password string) (user *db.User, err error) {
	l, err := ldap.DialURL(a.URL, ldap.DialWithDialer(&net.Dialer{Timeout: ldapTimeout}))
	if err != nil {
		logger.Error("Failed to connect to LDAP server", "url", a.URL, "error", err)

		return nil, err
	}

	l.SetTimeout(ldapTimeout)

	defer func() {
		if closeErr := l.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("failed to close LDAP connection: %w", closeErr)
		}
	}()

	err = l.Bind(a.BindDN, a.Password)
	if err != nil {
		logger.Error("Failed to bind to LDAP server", "bindDN", a.BindDN, "error", err)

		return nil, err
	}

	// LoginFilter is in the form (&(objectClass=person)(uid={{username}}))
	lgQueryFilter := strings.ReplaceAll(a.LoginFilter, "{{username}}", ldap.EscapeFilter(username))

	logger.Debug("LDAP login filter", "filter", lgQueryFilter)

	searchRequest := ldap.NewSearchRequest(
		a.UserBaseDN,
		ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 2, int(ldapTimeout/time.Second), false,
		lgQueryFilter, []string{"dn", a.MailAttribute, a.UsernameAttribute, "memberOf"},
		nil,
	)

	sr, err := l.Search(searchRequest)
	if ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) {
		return nil, ErrTooManyUsers
	}

	if err != nil {
		logger.Error("Failed to search for user in LDAP", "baseDN", a.UserBaseDN, "username", username, "error", err)

		return nil, err
	}

	if len(sr.Entries) == 0 {
		return nil, ErrUserNotFound
	} else if len(sr.Entries) > 1 {
		return nil, ErrTooManyUsers
	}

	// The directory matches the username with its own rules (case, other
	// attributes in the filter): accept only the exact stored value, so that
	// one entry has one account
	if names := sr.Entries[0].GetEqualFoldAttributeValues(a.UsernameAttribute); len(names) != 1 || names[0] != username {
		return nil, ErrUserNotFound
	}

	userDN := sr.Entries[0].DN

	err = l.Bind(userDN, password)
	if err != nil {
		return nil, ErrPasswordMismatch
	}

	email := sr.Entries[0].GetAttributeValue(a.MailAttribute)

	err = l.Bind(a.BindDN, a.Password)
	if err != nil {
		logger.Error("Failed to bind to LDAP server", "bindDN", a.BindDN, "error", err)

		return nil, err
	}

	role := db.RoleUser

	if a.AdminGroupDN != "" {
		if slices.Contains(sr.Entries[0].GetAttributeValues("memberOf"), a.AdminGroupDN) {
			role = db.RoleAdmin
		}
	}

	if a.MaintainerGroupDN != "" && role == db.RoleUser {
		if slices.Contains(sr.Entries[0].GetAttributeValues("memberOf"), a.MaintainerGroupDN) {
			role = db.RoleMaintainer
		}
	}

	u, err := db.GetUserByUsernameAndRealmID(username, a.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			logger.Info("User not found in local DB, creating new user", "username", username)

			newUser := db.User{
				Username: username,
				Password: nil, // Password is not stored for external users
				Email:    email,
				Role:     role,
				RealmID:  a.ID,
			}

			err = db.CreateUser(&newUser)
			if err != nil {
				logger.Error("Failed to create new user in local DB", "username", username, "error", err)

				return nil, err
			}

			return &newUser, nil
		}

		logger.Error("Failed to get user by username from local DB", "username", username, "error", err)

		return nil, err
	}

	// Mail and role follow the directory
	if u.Email != email || u.Role != role {
		u.Email = email
		u.Role = role

		err = db.UpdateUserEmailAndRole(&u)
		if err != nil {
			logger.Error("Failed to update user email and role", "username", username, "role", role, "error", err)

			return nil, err
		}
	}

	return &u, nil
}

func (a *ldapAuthenticator) LoadConfigFromDB(realmID uint) error {
	ldapRealm, err := db.GetLDAPRealmByID(realmID)
	if err != nil {
		logger.Error("Failed to get LDAP realm by ID", "realmID", realmID, "error", err)

		return err
	}

	a.ID = ldapRealm.ID
	a.URL = ldapRealm.URL
	a.UserBaseDN = ldapRealm.UserBaseDN
	a.BindDN = ldapRealm.BindDN
	a.Password = ldapRealm.Password
	a.LoginFilter = ldapRealm.LoginFilter
	a.MaintainerGroupDN = ldapRealm.MaintainerGroupDN
	a.AdminGroupDN = ldapRealm.AdminGroupDN
	a.MailAttribute = ldapRealm.MailAttribute
	a.UsernameAttribute = ldapRealm.UsernameAttribute

	return nil
}
func VerifyLDAPURL(lurl string) error {
	if lurl == "" {
		return errors.Join(ErrInvalidConfig, errors.New("LDAP URL cannot be empty"))
	}

	ldapURL, err := url.Parse(lurl)
	if err != nil || (ldapURL.Scheme != "ldap" && ldapURL.Scheme != "ldaps") {
		return errors.Join(ErrInvalidConfig, errors.New("invalid LDAP URL"))
	}

	warnIfPlainLDAP(ldapURL)

	return nil
}

func warnIfPlainLDAP(u *url.URL) {
	if u.Scheme == "ldap" {
		logger.Warn("LDAP realm uses ldap://, the bind and user passwords cross the network in clear; use ldaps://", "url", u.Redacted())
	}
}

func VerifyLDAPLoginFilter(login string) error {
	if login == "" {
		return errors.Join(ErrInvalidConfig, errors.New("login filter cannot be empty"))
	}

	if !strings.Contains(login, "{{username}}") {
		return errors.Join(ErrInvalidConfig, errors.New("login filter must contain {{username}} placeholder"))
	}

	return nil
}

func VerifyLDAPAttribute(name, attr string) error {
	if attr == "" {
		return errors.Join(ErrInvalidConfig, fmt.Errorf("%s attribute cannot be empty", name))
	}

	return nil
}

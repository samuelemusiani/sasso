package auth

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"

	"golang.org/x/crypto/bcrypt"
	"samuelemusiani/sasso/server/db"
)

var (
	logger *slog.Logger

	ErrUserNotFound     = errors.New("user not found")
	ErrPasswordMismatch = errors.New("password mismatch")
	ErrTooManyUsers     = errors.New("too many users found")

	ErrInvalidConfig = errors.New("invalid realm configuration")

	// dummyHash is compared when a local user does not exist, so that the
	// answer takes as long as for a wrong password
	dummyHash []byte
)

func Init(l *slog.Logger) error {
	logger = l

	var err error

	dummyHash, err = bcrypt.GenerateFromPassword([]byte("dummy"), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("failed to hash the dummy password: %w", err)
	}

	realms, err := db.GetAllRealms()
	if err != nil {
		return err
	}

	for _, r := range realms {
		if r.Type != db.LDAPRealmType {
			continue
		}

		ldapRealm, err := db.GetLDAPRealmByID(r.ID)
		if err != nil {
			return err
		}

		if u, err := url.Parse(ldapRealm.URL); err == nil {
			warnIfPlainLDAP(u)
		}
	}

	return nil
}

type Authenticator interface {
	// This function is used to authenticate a user based on their username, password
	// If the user exists in an external realm, a local user will be created.
	// If the user already exists in the database, it will be updated.
	Login(username, password string) (*db.User, error)
	LoadConfigFromDB(realmID uint) error
}

// Authenticate authenticates a user based on the provided username, password,
// and realm ID.
func Authenticate(username, password string, realm uint) (*db.User, error) {
	dbRealm, err := db.GetRealmByID(realm)
	if err != nil {
		logger.Error("Failed to get realm by ID", "realmID", realm, "error", err)

		return nil, err
	}

	var l Authenticator

	switch dbRealm.Type {
	case db.LocalRealmType:
		logger.Debug("Using local authentication for realm", "realmID", realm)

		l = &localAuthenticator{}
	case db.LDAPRealmType:
		logger.Debug("Using LDAP authentication for realm", "realmID", realm)

		l = &ldapAuthenticator{}
	default:
		logger.Error("Unsupported realm type for authentication", "realmType", dbRealm.Type)

		return nil, errors.New("unsupported realm type for authentication")
	}

	err = l.LoadConfigFromDB(realm)
	if err != nil {
		logger.Error("Failed to load realm configuration from database", "realmID", realm, "error", err)

		return nil, err
	}

	user, err := l.Login(username, password)
	if err != nil {
		logger.Error("Failed to authenticate user", "username", username, "realmID", realm, "error", err)

		return nil, err
	}

	return user, nil
}

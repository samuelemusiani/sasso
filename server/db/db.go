package db

import (
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/seancfoley/ipaddress-go/ipaddr"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"samuelemusiani/sasso/server/config"
)

var (
	db     *gorm.DB
	logger *slog.Logger

	// Limits given to a user by CreateUser when the caller leaves them at zero
	newUserLimits config.NewUserLimits

	// Address block and prefix length for allocating new subnets
	network config.Network

	ErrNotFound               = errors.New("record not found")
	ErrForbidden              = errors.New("forbidden")
	ErrAlreadyExists          = errors.New("record already exists")
	ErrInsufficientResources  = errors.New("insufficient resources")
	ErrResourcesInUse         = errors.New("resources are in use")
	ErrNoSubnetAvailable      = errors.New("no subnet available")
	ErrNoAddressAvailable     = errors.New("no address available")
	ErrNetNotReady            = errors.New("net is not in the required status")
	ErrInterfaceStatusChanged = errors.New("interface status changed")
)

func Init(dbLogger *slog.Logger, c config.Database, newUser config.NewUserLimits, net config.Network) error {
	logger = dbLogger

	if err := checkConfig(&c, &newUser, &net); err != nil {
		return err
	}

	// Set before initUsers, which creates the admin user
	newUserLimits = newUser
	network = net

	var err error

	url := fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%d sslmode=disable", c.Host, c.User, c.Password, c.Database, c.Port)

	db, err = gorm.Open(postgres.Open(url), &gorm.Config{
		Logger: gormlogger.New(
			log.New(os.Stdout, "\r\n", log.LstdFlags),
			gormlogger.Config{
				SlowThreshold:             time.Second,
				LogLevel:                  gormlogger.Error,
				IgnoreRecordNotFoundError: true,
				Colorful:                  true,
			},
		),
	})
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}

	err = db.Use(&ErrorMetricsPlugin{})
	if err != nil {
		return fmt.Errorf("failed to initialize error metrics plugin: %w", err)
	}

	err = initGlobals()
	if err != nil {
		return fmt.Errorf("failed to initialize globals: %w", err)
	}

	err = initRealms()
	if err != nil {
		return fmt.Errorf("failed to initialize realms: %w", err)
	}

	err = initBackupRequests()
	if err != nil {
		return fmt.Errorf("failed to initialize backup requests: %w", err)
	}

	err = initNotifications()
	if err != nil {
		return fmt.Errorf("failed to initialize notifications: %w", err)
	}

	err = initGroupResources()
	if err != nil {
		return fmt.Errorf("failed to initialize group resources: %w", err)
	}

	err = initWireguardPeers()
	if err != nil {
		return fmt.Errorf("failed to initialize wireguard config: %w", err)
	}

	err = initVMExpirationNotifications()
	if err != nil {
		return fmt.Errorf("failed to initialize VM expiration notifications: %w", err)
	}

	err = initGroups()
	if err != nil {
		return fmt.Errorf("failed to initialize groups: %w", err)
	}

	err = initSettings()
	if err != nil {
		return fmt.Errorf("failed to initialize settings: %w", err)
	}

	err = initUsers()
	if err != nil {
		return fmt.Errorf("failed to initialize users: %w", err)
	}

	err = initVMs()
	if err != nil {
		return fmt.Errorf("failed to initialize VMs: %w", err)
	}

	err = initPortForwards()
	if err != nil {
		return fmt.Errorf("failed to initialize port forwards: %w", err)
	}

	err = initNetworks()
	if err != nil {
		return fmt.Errorf("failed to initialize networks: %w", err)
	}

	err = initInterfaces()
	if err != nil {
		return fmt.Errorf("failed to initialize interfaces: %w", err)
	}

	err = initSSHKeys()
	if err != nil {
		return fmt.Errorf("failed to initialize ssh keys: %w", err)
	}

	err = initTelegramBots()
	if err != nil {
		return fmt.Errorf("failed to initialize telegram bots: %w", err)
	}

	return nil
}

type Globals struct {
	gorm.Model

	Version string
}

func initGlobals() error {
	err := db.AutoMigrate(&Globals{})
	if err != nil {
		return fmt.Errorf("failed to migrate globals table: %w", err)
	}

	var globals Globals
	db.First(&globals)

	currentVersion := "0.0.1"

	if globals.Version == currentVersion {
		return nil
	}

	logger.Info("Database version mismatch", "old", globals.Version, "current", currentVersion)
	globals.Version = currentVersion

	err = db.Save(&globals).Error
	if err != nil {
		return fmt.Errorf("failed to update database version: %w", err)
	}

	return nil
}

func checkConfig(c *config.Database, newUser *config.NewUserLimits, net *config.Network) error {
	if c.User == "" {
		return errors.New("database user is empty")
	}

	if c.Password == "" {
		return errors.New("database password is empty")
	}

	if c.Database == "" {
		return errors.New("database name is empty")
	}

	if c.Host == "" {
		return errors.New("database host is empty")
	}

	if c.Port == 0 {
		return errors.New("database port is empty")
	}

	if newUser.MaxCores == 0 {
		return errors.New("new user max cores cannot be zero")
	}

	if newUser.MaxRAM == 0 {
		return errors.New("new user max RAM cannot be zero")
	}

	if newUser.MaxDisk == 0 {
		return errors.New("new user max disk cannot be zero")
	}

	if newUser.MaxNets == 0 {
		return errors.New("new user max nets cannot be zero")
	}

	block, err := ipaddr.NewIPAddressString(net.UsableSubnet).ToAddress()
	if err != nil || block == nil || !block.IsIPv4() || !block.IsPrefixBlock() {
		return fmt.Errorf("network usable subnet %q is not an IPv4 prefix like 10.254.0.0/16", net.UsableSubnet)
	}

	blockPrefix := block.GetPrefixLen().Len()
	if net.NewSubnetPrefix < blockPrefix || net.NewSubnetPrefix > 30 {
		return fmt.Errorf("network new subnet prefix %d must be between %d (the prefix of the usable subnet) and 30", net.NewSubnetPrefix, blockPrefix)
	}

	return nil
}

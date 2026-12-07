// This package provides an interface to handle the creation and management of
// the networks interfaces on the Router. Multiple implementation can be
// possible.
package gateway

import (
	"errors"
	"fmt"
	"log/slog"

	"samuelemusiani/sasso/router/config"
)

var (
	logger        *slog.Logger
	globalGateway Gateway

	ErrUnsupportedGatewayType = errors.New("unsupported gateway type")
)

type Interface struct {
	// Local ID on the Router (usually it's the interface number as linux sees it)
	LocalID uint
	VNet    string
	VNetID  uint32

	Subnet string
	// Address of the router in the subnet, without prefix length
	RouterIP string

	// Name of the interface on the gateway. enpXsY or ethX or similar
	FirewallInterfaceName string
}

func Init(l *slog.Logger, c config.Gateway) error {
	logger = l

	switch c.Type {
	case "linux":
		lg := NewLinuxGateway()

		err := lg.Init(c)
		if err != nil {
			return fmt.Errorf("failed to initialize linux gateway: %w", err)
		}

		globalGateway = lg
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedGatewayType, c.Type)
	}

	return nil
}

func Get() Gateway {
	return globalGateway
}

type Gateway interface {
	// Initialize the gateway with the given configuration. This should be called
	// once before any other method.
	Init(c config.Gateway) error
	NewInterface(vnet string, vnetID uint32, subnet, routerIP string) (*Interface, error)
	RemoveInterface(id uint) error
	// VerifyInterface checks if the interface with the LocalID of iface is
	// configured on the gateway as described by the other fields of iface. It
	// returns true if the interface is correctly configured, false otherwise
	VerifyInterface(iface *Interface) (bool, error)
	// GetAllInterfaces returns all the interfaces configured on the gateway. This
	// can be used to check if the current applied status is consistent with
	// wanted status.
	GetAllInterfaces() ([]*Interface, error)
}

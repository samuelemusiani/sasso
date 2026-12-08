package db

import (
	"errors"
	"fmt"
	"time"

	"github.com/seancfoley/ipaddress-go/ipaddr"
	"gorm.io/gorm"
)

// wireguardPeerCreationLockKey names the transaction-level advisory lock
// taken by CreateWireguardPeer, so that two peers never get the same address
// and a user never goes over the limit of peers. Postgres turns it into the
// lock key with hashtext.
const wireguardPeerCreationLockKey = "sasso:wireguard-peer-creation"

// WireguardPeer is a WireGuard profile of a user
type WireguardPeer struct {
	ID        uint `gorm:"primaryKey"`
	CreatedAt time.Time
	UpdatedAt time.Time

	IP             string `gorm:"not null;uniqueIndex"` // Address of the peer, with the /32 prefix length
	PeerPrivateKey string `gorm:"not null"`             // Base64 encoded private key of the peer

	UserID uint `gorm:"not null;index"`
}

func initWireguardPeers() error {
	return db.AutoMigrate(&WireguardPeer{})
}

func GetWireguardPeerByUserID(userID uint) ([]WireguardPeer, error) {
	var vpnConfigs []WireguardPeer

	result := db.Where("user_id = ?", userID).Find(&vpnConfigs)
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return []WireguardPeer{}, nil
		}

		return nil, fmt.Errorf("failed to retrieve wireguard peers by user ID: %w", result.Error)
	}

	return vpnConfigs, nil
}

func CreateWireguardPeer(userID, maxPeers uint, vpnSubnet, privateKey string) (*WireguardPeer, error) {
	peer := &WireguardPeer{
		PeerPrivateKey: privateKey,
		UserID:         userID,
	}

	err := db.Transaction(func(tx *gorm.DB) error {
		err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", wireguardPeerCreationLockKey).Error
		if err != nil {
			return fmt.Errorf("failed to lock wireguard peer creation: %w", err)
		}

		var count int64

		err = tx.Model(&WireguardPeer{}).Where("user_id = ?", userID).Count(&count).Error
		if err != nil {
			return fmt.Errorf("failed to count wireguard peers of user: %w", err)
		}

		if count >= int64(maxPeers) {
			return ErrInsufficientResources
		}

		var usedAddresses []string

		err = tx.Model(&WireguardPeer{}).Pluck("ip", &usedAddresses).Error
		if err != nil {
			return fmt.Errorf("failed to get used wireguard addresses: %w", err)
		}

		peer.IP, err = nextFreeVPNAddress(vpnSubnet, usedAddresses)
		if err != nil {
			return err
		}

		err = tx.Create(peer).Error
		if err != nil {
			return fmt.Errorf("failed to create wireguard peer: %w", err)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return peer, nil
}

// nextFreeVPNAddress returns, with the /32 prefix length, the first address of
// subnet that is not in used.
func nextFreeVPNAddress(subnet string, used []string) (string, error) {
	block, err := ipaddr.NewIPAddressString(subnet).ToAddress()
	if err != nil || block == nil || !block.IsIPv4() || !block.IsPrefixBlock() {
		return "", fmt.Errorf("vpn subnet %q is not an IPv4 prefix", subnet)
	}

	block = block.WithoutPrefixLen()

	usedSet := make(map[string]struct{}, len(used))

	for _, s := range used {
		addr := ipaddr.NewIPAddressString(s).GetAddress()
		if addr == nil || !addr.IsIPv4() {
			return "", fmt.Errorf("used vpn address %q is not a valid IPv4 address", s)
		}

		usedSet[addr.WithoutPrefixLen().String()] = struct{}{}
	}

	network := block.GetLower()
	broadcast := block.GetUpper()
	reserved := broadcast.Increment(-1)

	iterator := block.Iterator()
	for iterator.HasNext() {
		addr := iterator.Next()

		if addr.Equal(network) || addr.Equal(broadcast) || addr.Equal(reserved) {
			continue
		}

		in24 := addr.SetPrefixLen(24)
		if in24.IsZeroHost() || in24.IsMaxHost() {
			continue
		}

		if _, ok := usedSet[addr.String()]; ok {
			continue
		}

		return addr.SetPrefixLen(32).String(), nil
	}

	return "", ErrNoAddressAvailable
}

func GetAllWireguardPeers() ([]WireguardPeer, error) {
	var vpnConfigs []WireguardPeer

	result := db.Find(&vpnConfigs)
	if result.Error != nil {
		return nil, fmt.Errorf("failed to retrieve all wireguard peers: %w", result.Error)
	}

	return vpnConfigs, nil
}

func DeleteWireguardPeerByIDAndUserID(id uint, userID uint) error {
	result := db.Where("id = ? AND user_id = ?", id, userID).Delete(&WireguardPeer{})
	if result.Error != nil {
		if errors.Is(result.Error, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}

		return fmt.Errorf("failed to delete wireguard peer by ID and user ID: %w", result.Error)
	}

	return nil
}

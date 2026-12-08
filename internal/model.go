package internal

type Net struct {
	ID uint `json:"id"` // Unique identifier

	Zone string `json:"zone"` // Name of the Proxmox zone
	Name string `json:"name"` // Name of the VNet in Proxmox
	Tag  uint32 `json:"tag"`  // VXLAN tag in Proxmox

	Subnet  string `json:"subnet"`  // CIDR notation of the subnet
	Gateway string `json:"gateway"` // IP address of the gateway, without prefix length

	UserIDs []uint `json:"user_ids"` // IDs of users who have access to this network
}

// WireguardPeer is what the VPN service needs to configure a peer. The
// private key of the peer never leaves the server.
type WireguardPeer struct {
	ID     uint `json:"id"`
	UserID uint `json:"user_id"`

	IP        string `json:"ip"`         // Address of the peer, with the /32 prefix length
	PublicKey string `json:"public_key"` // Base64 encoded public key of the peer
}

type PortForward struct {
	ID       uint   `json:"id"`
	OutPort  uint16 `json:"out_port"`
	DestPort uint16 `json:"dest_port"`
	DestIP   string `json:"dest_ip"`
}

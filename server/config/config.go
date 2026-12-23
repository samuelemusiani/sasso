package config

import (
	"time"

	"github.com/BurntSushi/toml"
)

type Config struct {
	PublicServer  Server        `toml:"public_server"`
	PrivateServer Server        `toml:"private_server"`
	Database      Database      `toml:"database"`
	Secrets       Secrets       `toml:"secrets"`
	Proxmox       Proxmox       `toml:"proxmox"`
	Notifications Notifications `toml:"notifications"`
	PortForwards  PortForwards  `toml:"port_forwards"`
	Limits        Limits        `toml:"limits"`
	Network       Network       `toml:"network"`
	Wireguard     Wireguard     `toml:"wireguard"`
}

type Server struct {
	Bind            string        `toml:"bind"`
	LogRequests     bool          `toml:"log_requests"`
	ShutdownTimeout time.Duration `toml:"shutdown_timeout"`
	TrustedProxies  []string      `toml:"trusted_proxies"`
}

type Database struct {
	User     string `toml:"user"`
	Password string `toml:"password"`
	Database string `toml:"database"`
	Host     string `toml:"host"`
	Port     uint16 `toml:"port"`
}

type Secrets struct {
	Key  string `toml:"key"`
	Path string `toml:"path"`

	InternalSecret string `toml:"internal_secret"`
}

type Proxmox struct {
	URL                string            `toml:"url"`
	TokenID            string            `toml:"token_id"`
	Secret             string            `toml:"secret"`
	InsecureSkipVerify bool              `toml:"insecure_skip_verify"`
	Templates          map[string]uint64 `toml:"templates"`
	Clone              ProxmoxClone      `toml:"clone"`
	Network            ProxmoxNetwork    `toml:"network"`
	Backup             ProxmoxBackup     `toml:"backup"`
}

type ProxmoxClone struct {
	TargetNode     string `toml:"target_node"`
	IDTemplate     string `toml:"id_template"`
	VMIDUserDigits int    `toml:"vmid_user_digits"`
	VMIDVMDigits   int    `toml:"vmid_vm_digits"`
	Full           bool   `toml:"full"`
	UserVMNames    bool   `toml:"user_vm_names"`
	EnableFirewall bool   `toml:"enable_firewall"`
	Pool           string `toml:"pool"`

	MTU ProxmoxCloneMTU `toml:"mtu"`
}

type ProxmoxCloneMTU struct {
	Set          bool   `toml:"set"`
	SameAsBridge bool   `toml:"same_as_bridge"`
	MTU          uint16 `toml:"mtu"`
}

type ProxmoxNetwork struct {
	SDNZone      string `toml:"sdn_zone"`
	VXLANIDStart uint32 `toml:"vxlan_id_start"`
	VXLANIDEnd   uint32 `toml:"vxlan_id_end"`
}

type ProxmoxBackup struct {
	Storage string `toml:"storage"`
}

type Notifications struct {
	Enabled      bool `toml:"enabled"`
	RateLimits   bool `toml:"rate_limits"`
	MaxPerDay    uint `toml:"max_per_day"`
	MaxPerMinute uint `toml:"max_per_minute"`
	// Daily budget of each recipient, within the global limits above
	MaxPerUserPerDay uint `toml:"max_per_user_per_day"`

	Email Email `toml:"email"`
}

type Email struct {
	Enabled    bool   `toml:"enabled"`
	Username   string `toml:"username"`
	Password   string `toml:"password"`
	SMTPServer string `toml:"smtp_server"`
}

type PortForwards struct {
	MaxPort  uint16 `toml:"max_port"`
	MinPort  uint16 `toml:"min_port"`
	PublicIP string `toml:"public_ip"`
}

type Network struct {
	UsableSubnet    string `toml:"usable_subnet"`
	NewSubnetPrefix int    `toml:"new_subnet_prefix"`
}

// Wireguard describes the WireGuard server of the VPN service. It is used to
// allocate the address of new peers and to build their configuration file.
type Wireguard struct {
	PublicKey string `toml:"public_key"`
	Endpoint  string `toml:"endpoint"`
	VPNSubnet string `toml:"vpn_subnet"`
	// ListenPort is the port the interface listens on. Zero means the port of
	// Endpoint.
	ListenPort uint16 `toml:"listen_port"`
}

type Limits struct {
	MaxGroupsPerUser             uint `toml:"max_groups_per_user"`
	MaxWireguardProfilesPerUser  uint `toml:"max_wireguard_profiles_per_user"`
	MaxPendingInvitationsPerUser uint `toml:"max_pending_invitations_per_user"`
	MaxSSHKeysPerUser            uint `toml:"max_ssh_keys_per_user"`
	MaxTelegramBotsPerUser       uint `toml:"max_telegram_bots_per_user"`

	NewUser NewUserLimits `toml:"new_user"`
}

// NewUserLimits are the limits given to a user when the account is created
type NewUserLimits struct {
	MaxCores uint `toml:"max_cores"`
	MaxRAM   uint `toml:"max_ram"`
	MaxDisk  uint `toml:"max_disk"`
	MaxNets  uint `toml:"max_nets"`
}

var config Config

func Get() *Config {
	return &config
}

func Parse(path string) error {
	_, err := toml.DecodeFile(path, &config)

	return err
}

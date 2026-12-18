package config

import "github.com/BurntSushi/toml"

type Config struct {
	Server   Server   `toml:"server"`
	Gateway  Gateway  `toml:"gateway"`  // DONE
	Firewall Firewall `toml:"firewall"` // DONE
	Metrics  Metrics  `toml:"metrics"`
}

type Server struct {
	Endpoint string `toml:"endpoint"`
	Secret   string `toml:"secret"`
}

type Gateway struct {
	Type  string             `toml:"type"`
	Linux LinuxGatewayConfig `toml:"linux"`
}

type LinuxGatewayConfig struct {
	Port  uint16   `toml:"port"`
	Peers []string `toml:"peers"`
	MTU   uint16   `toml:"mtu"`
}

type Firewall struct {
	Type      string                  `toml:"type"`
	Shorewall ShorewallFirewallConfig `toml:"shorewall"`
}

type ShorewallFirewallConfig struct {
	ExternalZone string `toml:"external_zone"`
	VMZone       string `toml:"vm_zone"`
	PublicIP     string `toml:"public_ip"`
	BasePath     string `toml:"base_path"`
	ID           string `toml:"id"`
}

type Metrics struct {
	Bind string `toml:"bind"`
}

var config Config

func Get() *Config {
	return &config
}

func Parse(path string) error {
	_, err := toml.DecodeFile(path, &config)

	return err
}

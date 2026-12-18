package config

import (
	"github.com/BurntSushi/toml"
)

type Config struct {
	Server    Server    `toml:"server"`
	Wireguard Wireguard `toml:"wireguard"`
	Firewall  Firewall  `toml:"firewall"`
	Metrics   Metrics   `toml:"metrics"`
}

type Server struct {
	Endpoint string `toml:"endpoint"`
	Secret   string `toml:"secret"`
}

type Wireguard struct {
	Interface string `toml:"interface_name"`
}

type Firewall struct {
	Type      string                  `toml:"type"`
	Shorewall ShorewallFirewallConfig `toml:"shorewall"`
}

type ShorewallFirewallConfig struct {
	VPNZone   string `toml:"vpn"`
	SassoZone string `toml:"sasso"`
	BasePath  string `toml:"base_path"`
	ID        string `toml:"id"`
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

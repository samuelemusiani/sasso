package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"slices"
	"time"

	"samuelemusiani/sasso/internal"
	"samuelemusiani/sasso/vpn/config"
	"samuelemusiani/sasso/vpn/fw"
	"samuelemusiani/sasso/vpn/wg"
)

func checkConfig(serverConfig config.Server) error {
	if serverConfig.Endpoint == "" {
		return errors.New("server endpoint is empty")
	}

	if serverConfig.Secret == "" {
		return errors.New("server secret is empty")
	}

	// Endpoint should be a valid URL
	_, err := url.Parse(serverConfig.Endpoint)
	if err != nil {
		return errors.New("server endpoint is not a valid URL")
	}

	return nil
}

func worker(parentCtx context.Context, logger *slog.Logger, dev *wg.Interface, firewall fw.Firewall, serverConfig config.Server) {
	logger.Info("worker started")

	// failed is true if any part of the last cycle failed
	failed := false

	for {
		timeToSleep := 5 * time.Second
		if failed {
			timeToSleep = 10 * time.Second
		}

		select {
		case <-time.After(timeToSleep):
		case <-parentCtx.Done():
			logger.Info("worker shutting down")

			return
		}

		// This worker takes care of two things:
		// 1. WireGuard peers (peers of the WireGuard interface)
		// 2. Access of the peers to the nets (rules on the firewall)
		//
		// The server state is the wanted state, the host (WireGuard interface
		// and firewall rules) is the current state. Each cycle fetches the
		// server state and reconciles the host to it. If the peers cannot be
		// fetched, the host is left untouched. If only the nets cannot be
		// fetched, the peers are applied and the firewall is left untouched.
		failed = false

		// ----- peers -----

		peers, err := internal.FetchWireguardPeers(parentCtx, serverConfig.Endpoint, serverConfig.Secret)
		if err != nil {
			logger.Error("failed to fetch wireguard peers from main server", "error", err)

			failed = true

			continue
		}

		peers = validWireguardPeers(logger, peers)

		err = applyWireguardPeers(logger, dev, peers)
		if err != nil {
			logger.Error("failed to apply wireguard peers", "error", err)

			failed = true
		}

		// ----- nets -----

		nets, err := internal.FetchNets(parentCtx, serverConfig.Endpoint, serverConfig.Secret)
		if err != nil {
			logger.Error("failed to fetch nets from main server", "error", err)

			failed = true

			continue
		}

		// The server allocates the addresses when a net is created, so they
		// should never be empty. A net without them cannot get a rule.
		nets = slices.DeleteFunc(nets, func(n internal.Net) bool {
			if n.Subnet == "" {
				logger.Error("net from main server has an empty subnet, skipping it", "vnet", n.Name)

				return true
			}

			return false
		})

		err = applyNetsToFirewall(firewall, peers, nets)
		if err != nil {
			logger.Error("failed to apply nets to firewall", "error", err)

			failed = true
		}
	}
}

// validWireguardPeers returns the peers with a valid public key and IPv4
// address, with the address in the canonical a.b.c.d/32 form. The other
// peers cannot be configured, so they are logged and dropped.
func validWireguardPeers(logger *slog.Logger, peers []internal.WireguardPeer) []internal.WireguardPeer {
	valid := make([]internal.WireguardPeer, 0, len(peers))

	for _, p := range peers {
		key, err := base64.StdEncoding.DecodeString(p.PublicKey)
		if err != nil || len(key) != 32 {
			logger.Error("wireguard peer from main server has an invalid public key, skipping it", "peer_id", p.ID)

			continue
		}

		prefix, err := netip.ParsePrefix(p.IP)
		if err != nil {
			addr, addrErr := netip.ParseAddr(p.IP)
			if addrErr != nil {
				logger.Error("wireguard peer from main server has an invalid address, skipping it", "peer_id", p.ID, "ip", p.IP)

				continue
			}

			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}

		if !prefix.Addr().Is4() || prefix.Bits() != 32 {
			logger.Error("wireguard peer from main server has an address that is not a single IPv4 address, skipping it", "peer_id", p.ID, "ip", p.IP)

			continue
		}

		p.IP = prefix.String()
		valid = append(valid, p)
	}

	return valid
}

// applyWireguardPeers makes the peers of dev match peers: it removes the
// peers that are not in peers and sets the peers that are missing or have
// different allowed IPs. It goes on after a failure and returns all of them.
func applyWireguardPeers(logger *slog.Logger, dev *wg.Interface, peers []internal.WireguardPeer) error {
	current, err := dev.Peers()
	if err != nil {
		return fmt.Errorf("failed to get current wireguard peers: %w", err)
	}

	wanted := make(map[string]string, len(peers))
	for _, p := range peers {
		wanted[p.PublicKey] = p.IP
	}

	var errs []error

	// Removing first frees the addresses of deleted peers before they are
	// set on new peers
	for publicKey := range current {
		if _, ok := wanted[publicKey]; ok {
			continue
		}

		err = dev.RemovePeer(publicKey)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		logger.Info("removed wireguard peer", "public_key", publicKey)
	}

	for _, p := range peers {
		allowedIPs, ok := current[p.PublicKey]
		if ok && slices.Equal(allowedIPs, []string{p.IP}) {
			continue
		}

		err = dev.SetPeer(p.PublicKey, p.IP)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		logger.Info("set wireguard peer", "peer_id", p.ID, "public_key", p.PublicKey, "ip", p.IP)
	}

	return errors.Join(errs...)
}

func applyNetsToFirewall(firewall fw.Firewall, wireguardPeers []internal.WireguardPeer, nets []internal.Net) error {
	var rules []fw.Rule

	for _, peer := range wireguardPeers {
		for _, net := range nets {
			if slices.Contains(net.UserIDs, peer.UserID) {
				rules = append(rules, firewall.CreateAllowRule(peer.IP, net.Subnet))
			}
		}
	}

	return firewall.ApplyRules(rules)
}

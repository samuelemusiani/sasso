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
	"samuelemusiani/sasso/internal/metrics"
	"samuelemusiani/sasso/vpn/config"
	"samuelemusiani/sasso/vpn/fw"
	"samuelemusiani/sasso/vpn/wg"
)

const stageInterface = "interface"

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
		//
		// The interface itself (key, port, address) is set up by hand. It is
		// only checked against the server config: if it does not match, the
		// cycle fails and neither the peers nor the firewall are applied.
		failed = false

		// ----- peers -----

		wanted, err := internal.FetchWireguard(parentCtx, serverConfig.Endpoint, serverConfig.Secret)
		if err != nil {
			logger.Error("failed to fetch wireguard peers from main server", "error", err)

			failed = true

			metrics.Error("peers", metrics.StageFetch)

			continue
		}

		peers := validWireguardPeers(logger, wanted.Peers)
		metrics.SetInvalid("peer", len(wanted.Peers)-len(peers))

		state, err := dev.State()
		if err != nil {
			logger.Error("failed to get current wireguard interface state", "error", err)

			failed = true

			metrics.Error("peers", metrics.StageApply)

			continue
		}

		metrics.SetHost("peer", len(state.Peers))

		var mismatches []error

		if state.PublicKey != wanted.Interface.PublicKey {
			mismatches = append(mismatches, fmt.Errorf("public key is %q, server config has %q", state.PublicKey, wanted.Interface.PublicKey))
		}

		if state.ListenPort != wanted.Interface.ListenPort {
			mismatches = append(mismatches, fmt.Errorf("listen port is %d, server config has %d", state.ListenPort, wanted.Interface.ListenPort))
		}

		if !slices.Contains(state.Addresses, wanted.Interface.Address) {
			mismatches = append(mismatches, fmt.Errorf("addresses are %v, server config has %q", state.Addresses, wanted.Interface.Address))
		}

		if len(mismatches) > 0 {
			logger.Error("wireguard interface does not match the server config, not applying peers and firewall", "error", errors.Join(mismatches...))

			failed = true

			metrics.Error("peers", stageInterface)

			continue
		}

		err = applyWireguardPeers(logger, dev, state.Peers, peers)
		if err != nil {
			logger.Error("failed to apply wireguard peers", "error", err)

			failed = true

			metrics.Error("peers", metrics.StageApply)
		} else {
			metrics.Success("peers")
		}

		// ----- nets -----

		nets, err := internal.FetchNets(parentCtx, serverConfig.Endpoint, serverConfig.Secret)
		if err != nil {
			logger.Error("failed to fetch nets from main server", "error", err)

			failed = true

			metrics.Error("firewall", metrics.StageFetch)

			continue
		}

		fetchedNets := len(nets)

		// The server allocates the addresses when a net is created, so they
		// should never be empty. A net without them cannot get a rule.
		nets = slices.DeleteFunc(nets, func(n internal.Net) bool {
			if n.Subnet == "" {
				logger.Error("net from main server has an empty subnet, skipping it", "vnet", n.Name)

				return true
			}

			return false
		})
		metrics.SetInvalid("net", fetchedNets-len(nets))

		err = applyNetsToFirewall(firewall, peers, nets)
		if err != nil {
			logger.Error("failed to apply nets to firewall", "error", err)

			failed = true

			metrics.Error("firewall", metrics.StageApply)
		} else {
			metrics.Success("firewall")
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

// applyWireguardPeers makes the peers of dev, current, match peers: it
// removes the peers that are not in peers and sets the peers that are missing
// or have different allowed IPs. It goes on after a failure and returns all of
// them.
func applyWireguardPeers(logger *slog.Logger, dev *wg.Interface, current map[string][]string, peers []internal.WireguardPeer) error {
	wanted := make(map[string]string, len(peers))
	for _, p := range peers {
		wanted[p.PublicKey] = p.IP
	}

	var (
		errs []error
		err  error
	)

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
		metrics.Change("peer", metrics.ActionRemove)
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

		if ok {
			metrics.Change("peer", metrics.ActionFix)
		} else {
			metrics.Change("peer", metrics.ActionAdd)
		}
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

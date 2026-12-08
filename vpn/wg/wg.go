// Package wg reads and changes the peers of a WireGuard interface with the wg
// command.
package wg

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
)

// Interface is a WireGuard interface that already exists on the host
type Interface struct {
	name   string
	logger *slog.Logger
}

func New(logger *slog.Logger, name string) (*Interface, error) {
	if name == "" {
		return nil, errors.New("wireguard interface name is empty")
	}

	i := &Interface{name: name, logger: logger}

	_, stderr, err := i.execute("--version")
	if err != nil {
		return nil, fmt.Errorf("wg command not found or not executable: %w, stderr: %s", err, stderr)
	}

	_, stderr, err = i.execute("show", name)
	if err != nil {
		return nil, fmt.Errorf("wireguard interface %s does not exist: %w, stderr: %s", name, err, stderr)
	}

	return i, nil
}

func (i *Interface) execute(args ...string) (stdout string, stderr string, err error) {
	i.logger.Debug("Executing wg command", "args", args)

	var (
		stdoutBuff bytes.Buffer
		stderrBuff bytes.Buffer
	)

	cmd := exec.Command("wg", args...)
	cmd.Stdout = &stdoutBuff
	cmd.Stderr = &stderrBuff
	err = cmd.Run()

	return stdoutBuff.String(), stderrBuff.String(), err
}

// Peers returns the allowed IPs of each peer of the interface, sorted, by
// public key
func (i *Interface) Peers() (map[string][]string, error) {
	stdout, stderr, err := i.execute("show", i.name, "dump")
	if err != nil {
		return nil, fmt.Errorf("failed to dump peers: %w, stderr: %s", err, stderr)
	}

	// The first line is the interface, every other line is a peer: public
	// key, preshared key, endpoint, allowed IPs, latest handshake, received
	// bytes, sent bytes and persistent keepalive, separated by tabs
	peers := make(map[string][]string)

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	for _, l := range lines[1:] {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}

		fields := strings.Split(l, "\t")
		if len(fields) < 4 {
			return nil, fmt.Errorf("peer line of wg dump has %d fields, want at least 4", len(fields))
		}

		allowedIPs := []string{}
		if fields[3] != "(none)" {
			allowedIPs = strings.Split(fields[3], ",")
			slices.Sort(allowedIPs)
		}

		peers[fields[0]] = allowedIPs
	}

	return peers, nil
}

// SetPeer adds the peer to the interface, or replaces its allowed IPs if it
// is already there
func (i *Interface) SetPeer(publicKey, ip string) error {
	_, stderr, err := i.execute("set", i.name, "peer", publicKey, "allowed-ips", ip)
	if err != nil {
		return fmt.Errorf("failed to set peer %s: %w, stderr: %s", publicKey, err, stderr)
	}

	return nil
}

func (i *Interface) RemovePeer(publicKey string) error {
	_, stderr, err := i.execute("set", i.name, "peer", publicKey, "remove")
	if err != nil {
		return fmt.Errorf("failed to remove peer %s: %w, stderr: %s", publicKey, err, stderr)
	}

	return nil
}

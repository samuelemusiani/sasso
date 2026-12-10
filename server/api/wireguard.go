package api

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"samuelemusiani/sasso/internal"
	"samuelemusiani/sasso/server/db"
)

// newWireguardPrivateKey returns a new base64 encoded X25519 private key,
// clamped like the output of `wg genkey`.
func newWireguardPrivateKey() (string, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("failed to generate wireguard private key: %w", err)
	}

	b := key.Bytes()
	b[0] &= 248
	b[31] = (b[31] & 127) | 64

	return base64.StdEncoding.EncodeToString(b), nil
}

// wireguardPublicKey returns the base64 encoded public key of the base64
// encoded X25519 private key, like `wg pubkey`.
func wireguardPublicKey(privateKey string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(privateKey)
	if err != nil {
		return "", fmt.Errorf("private key is not valid base64: %w", err)
	}

	key, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return "", fmt.Errorf("private key is not a valid X25519 key: %w", err)
	}

	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()), nil
}

// wireguardConfigFile returns the WireGuard configuration file of the peer.
// The values that are the same for every peer come from the configuration of
// the server.
func wireguardConfigFile(p *db.WireguardPeer) string {
	fileTemplate := `[Interface]
Address = %s
PrivateKey = %s

[Peer]
PublicKey = %s
Endpoint = %s
AllowedIps = %s,%s`

	return fmt.Sprintf(fileTemplate, p.IP, p.PeerPrivateKey, wireguardConfig.PublicKey, wireguardConfig.Endpoint, vmsSubnet, wireguardConfig.VPNSubnet)
}

func internalWireguardPeers(w http.ResponseWriter, _ *http.Request) {
	wgPeers, err := db.GetAllWireguardPeers()
	if err != nil {
		logger.Error("Failed to get wireguard peers from DB", "error", err)
		http.Error(w, "Failed to get wireguard peers", http.StatusInternalServerError)

		return
	}

	peers := make([]internal.WireguardPeer, 0, len(wgPeers))

	for _, p := range wgPeers {
		publicKey, err := wireguardPublicKey(p.PeerPrivateKey)
		if err != nil {
			logger.Error("Wireguard peer has an invalid private key, skipping it", "peer_id", p.ID, "error", err)

			continue
		}

		peers = append(peers, internal.WireguardPeer{
			ID:        p.ID,
			UserID:    p.UserID,
			IP:        p.IP,
			PublicKey: publicKey,
		})
	}

	w.Header().Set("Content-Type", "application/json")

	res := internal.Wireguard{
		Interface: internal.WireguardInterface{
			PublicKey:  wireguardConfig.PublicKey,
			ListenPort: wireguardConfig.ListenPort,
			Address:    vpnServiceAddress,
		},
		Peers: peers,
	}

	if err := json.NewEncoder(w).Encode(res); err != nil {
		logger.Error("Failed to encode wireguard peers", "error", err)
		http.Error(w, "Failed to encode wireguard peers", http.StatusInternalServerError)

		return
	}
}

type returnConfig struct {
	ID        uint   `json:"id"`
	VPNConfig string `json:"vpn_config"`
}

func newReturnConfig(p *db.WireguardPeer) returnConfig {
	return returnConfig{
		ID:        p.ID,
		VPNConfig: base64.StdEncoding.EncodeToString([]byte(wireguardConfigFile(p))),
	}
}

func getUserWireguardPeers(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	wgPeers, err := db.GetWireguardPeerByUserID(userID)
	if err != nil {
		logger.Error("Failed to get wireguard peers for user from DB", "user_id", userID, "error", err)
		http.Error(w, "Failed to get wireguard peers for user", http.StatusInternalServerError)

		return
	}

	returnConfigs := make([]returnConfig, 0, len(wgPeers))
	for i := range wgPeers {
		returnConfigs = append(returnConfigs, newReturnConfig(&wgPeers[i]))
	}

	if err := json.NewEncoder(w).Encode(returnConfigs); err != nil {
		logger.Error("Failed to encode wireguard peers for user", "user_id", userID, "error", err)
		http.Error(w, "Failed to encode wireguard peers for user", http.StatusInternalServerError)

		return
	}
}

func addWireguardPeer(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	privateKey, err := newWireguardPrivateKey()
	if err != nil {
		logger.Error("failed to generate wireguard key for user", "user_id", userID, "error", err)
		http.Error(w, "Failed to create wireguard peer for user", http.StatusInternalServerError)

		return
	}

	wgPeer, err := db.CreateWireguardPeer(userID, limitsConfig.MaxWireguardProfilesPerUser, wireguardConfig.VPNSubnet, privateKey)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrInsufficientResources):
			http.Error(w, "Maximum number of wireguard peers reached for user", http.StatusBadRequest)
		case errors.Is(err, db.ErrNoAddressAvailable):
			http.Error(w, "No free VPN address available, contact an administrator", http.StatusServiceUnavailable)
		default:
			logger.Error("failed to create wireguard peer for user", "user_id", userID, "error", err)
			http.Error(w, "Failed to create wireguard peer for user", http.StatusInternalServerError)
		}

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)

	if err := json.NewEncoder(w).Encode(newReturnConfig(wgPeer)); err != nil {
		logger.Error("Failed to encode new wireguard peer for user", "user_id", userID, "error", err)
	}
}

func deleteWireguardPeer(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	svpnID := chi.URLParam(r, "id")

	vpnID, err := strconv.ParseUint(svpnID, 10, 32)
	if err != nil {
		http.Error(w, "Invalid VPN config ID format", http.StatusBadRequest)

		return
	}

	err = db.DeleteWireguardPeerByIDAndUserID(uint(vpnID), userID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "Wireguard peer not found", http.StatusNotFound)

			return
		}

		logger.Error("Failed to delete wireguard peer for user from DB", "user_id", userID, "vpn_id", vpnID, "error", err)
		http.Error(w, "Failed to delete wireguard peer for user", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

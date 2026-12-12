package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/jwtauth/v5"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/seancfoley/ipaddress-go/ipaddr"
	"samuelemusiani/sasso/internal/auth"
	"samuelemusiani/sasso/server/config"
)

var (
	publicRouter  *chi.Mux
	privateRouter *chi.Mux
	logger        *slog.Logger

	tokenAuth *jwtauth.JWTAuth

	privateServer *http.Server
	publicServer  *http.Server
	portForwards  config.PortForwards
	limitsConfig  config.Limits
	loginLimit    *loginLimiter

	wireguardConfig config.Wireguard
	// vpnServiceAddress is the address of the WireGuard interface of the VPN
	// service, with the prefix length of the VPN subnet
	vpnServiceAddress string
	// vmsSubnet is the address block of all the nets, routed through the VPN
	vmsSubnet string
)

const (
	maxBodyBytes      = 1 << 20
	maxLoginBodyBytes = 8 << 10
	maxHeaderBytes    = 64 << 10
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 120 * time.Second
)

// Config holds what the API needs to start. Key and FrontFS are prepared by
// main, the other fields come from the config file
type Config struct {
	Key            []byte
	InternalSecret string
	FrontFS        fs.FS
	PublicServer   config.Server
	PrivateServer  config.Server
	PortForwards   config.PortForwards
	Limits         config.Limits
	Network        config.Network
	Wireguard      config.Wireguard
}

func Init(apiLogger *slog.Logger, c Config) error { //nolint:maintidx
	// Logger
	logger = apiLogger

	if err := checkConfig(c); err != nil {
		return err
	}

	// Router
	publicRouter = chi.NewRouter()
	privateRouter = chi.NewRouter()

	// Servers
	publicServer = &http.Server{
		Addr:              c.PublicServer.Bind,
		Handler:           publicRouter,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	privateServer = &http.Server{
		Addr:              c.PrivateServer.Bind,
		Handler:           privateRouter,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	portForwards = c.PortForwards
	limitsConfig = c.Limits
	loginLimit = newLoginLimiter()
	vmsSubnet = c.Network.UsableSubnet

	if err := setWireguardVars(c.Wireguard); err != nil {
		return err
	}

	// Middleware
	if len(c.PublicServer.TrustedProxies) == 0 {
		logger.Warn("public server has no trusted proxies: X-Forwarded-For is ignored and the TCP peer is the client IP, so behind a reverse proxy every client gets the proxy's address")
	}

	publicRouter.Use(clientIPMiddleware(c.PublicServer.TrustedProxies))
	publicRouter.Use(middleware.Recoverer)
	publicRouter.Use(middleware.CleanPath)
	publicRouter.Use(middleware.RequestSize(maxBodyBytes))
	publicRouter.Use(middleware.SetHeader("Content-Security-Policy", "frame-ancestors 'none'"))
	publicRouter.Use(middleware.SetHeader("X-Content-Type-Options", "nosniff"))

	privateRouter.Use(clientIPMiddleware(c.PrivateServer.TrustedProxies))
	privateRouter.Use(middleware.Recoverer)
	privateRouter.Use(middleware.CleanPath)
	privateRouter.Use(middleware.RequestSize(maxBodyBytes))

	apiRouter := chi.NewRouter()

	if c.PublicServer.LogRequests {
		apiRouter.Use(middleware.Logger)
	}

	apiRouter.Use(middleware.Recoverer)
	apiRouter.Use(prometheusHandler("/api"))
	apiRouter.Use(middleware.Heartbeat("/api/ping"))

	if c.PrivateServer.LogRequests {
		privateRouter.Use(middleware.Logger)
	}

	privateRouter.Use(middleware.Recoverer)
	privateRouter.Use(prometheusHandler("/internal"))
	privateRouter.Use(middleware.Heartbeat("/internal/ping"))

	tokenAuth = jwtauth.New("HS256", c.Key, nil)

	// No auth routes
	apiRouter.Group(func(r chi.Router) {
		r.Get("/", routeRoot)
		r.Post("/login", login)
		r.Get("/login/realms", listRealms) // This is a duplicate of the admin route, but it's necessary for the login.
	})

	// Auth routes
	apiRouter.Group(func(r chi.Router) {
		r.Use(jwtauth.Verifier(tokenAuth))
		r.Use(jwtauth.Authenticator(tokenAuth))

		r.Get("/whoami", whoami)

		r.Get("/vm", vms)
		r.Get("/vm/templates", getVMTemplates)
		r.Post("/vm", newVM)

		// Group VM-specific endpoints with additional middleware
		r.Route("/vm/{vmid}", func(r chi.Router) {
			r.Use(validateVMOwnership())

			r.Get("/", getVM)
			r.Delete("/", deleteVM)

			r.Post("/start", changeVMState("start"))
			r.Post("/stop", changeVMState("stop"))
			r.Post("/restart", changeVMState("restart"))

			r.Get("/interface", getInterfacesForVM)
			r.Post("/interface", addInterface)

			r.Route("/interface/{ifaceid}", func(r chi.Router) {
				// Add Interface-specific middleware here (e.g., Interface ownership validation)
				r.Use(validateInterfaceOwnership())

				r.Put("/", updateInterface)
				r.Delete("/", deleteInterface)
			})

			r.Get("/backup", listBackups)
			r.Post("/backup", createBackup)

			r.Delete("/backup/{backupid}", deleteBackup)
			r.Post("/backup/{backupid}/restore", restoreBackup)
			r.Post("/backup/{backupid}/protect", protectBackup)

			r.Get("/backup/request", listBackupRequests)
			r.Get("/backup/request/{requestid}", getBackupRequest)

			r.Patch("/lifetime", updateVMLifetime)
			r.Patch("/resources", updateVMResources)
		})

		r.Post("/net", createNet)
		r.Get("/net", listNets)
		r.Put("/net/{id}", updateNet)
		r.Delete("/net/{id}", deleteNet)

		r.Get("/interfaces", getAllInterfaces)

		r.Get("/ssh-keys", getSSHKeys)
		r.Post("/ssh-keys", addSSHKey)
		r.Delete("/ssh-keys/{id}", deleteSSHKey)

		r.Get("/vpn/wireguard", getUserWireguardPeers)
		r.Post("/vpn/wireguard", addWireguardPeer)
		r.Delete("/vpn/wireguard/{id}", deleteWireguardPeer)

		r.Get("/port-forwards/public-ip", func(w http.ResponseWriter, _ *http.Request) {
			if err := json.NewEncoder(w).Encode(map[string]string{"public_ip": portForwards.PublicIP}); err != nil {
				logger.Error("marshaling public IP", "err", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)

				return
			}
		})

		r.Get("/port-forwards", listPortForwards)
		r.Post("/port-forwards", addPortForward)
		r.Delete("/port-forwards/{id}", deletePortForward)

		r.Get("/resources", getUserResources)

		r.Get("/notify/telegram", listTelegramBots)
		r.Post("/notify/telegram", createTelegramBot)
		r.Patch("/notify/telegram/{id}", enableDisableTelegramBot)
		r.Delete("/notify/telegram/{id}", deleteTelegramBot)
		r.Post("/notify/telegram/{id}/test", testTelegramBot)

		r.Get("/groups", listUserGroups)
		r.Post("/groups", createGroup)

		// This route does not require group ownership, as it's used to accept invitations
		r.Get("/groups/invites", listGroupInvitations)
		r.Patch("/groups/invites/{inviteid}", manageInvitation)

		r.Route("/groups/{groupid}", func(r chi.Router) {
			r.Use(validateGroupOwnership())
			r.Get("/", getGroup)
			r.Put("/", updateGroup)
			r.Delete("/", deleteGroup)

			// Invitations

			r.Get("/invites", getGroupPendingInvitations)
			r.Post("/invites", inviteUserToGroup)
			r.Delete("/invites/{inviteid}", revokeGroupInvitation)

			// Members management
			r.Get("/members", listGroupMembers)
			r.Get("/members/me", getMyGroupMembership)
			r.Delete("/members/me", leaveGroup)
			r.Delete("/members/{userid}", removeUserFromGroup)

			// Resources management
			r.Get("/resources", getGroupResources)
			r.Put("/resources", setGroupResources)
		})

		r.Post("/ip-check", checkIfIPInUse)

		r.Get("/settings", getUserSettings)
		r.Put("/settings", updateUserSettings)
	})

	// Admin Auth routes
	apiRouter.Group(func(r chi.Router) {
		r.Use(jwtauth.Verifier(tokenAuth))
		r.Use(AdminAuthenticator())

		r.Get("/admin/users", internalListUsers)
		r.Get("/admin/users/{id}", getUser)

		r.Get("/admin/groups", adminListGroups)
		r.Get("/admin/groups/{id}", adminGetGroup)
		r.Put("/admin/groups/{id}/resources", adminUpdateGroupResources)

		r.Get("/admin/realms", listRealms)
		r.Get("/admin/realms/{id}", getRealm)
		r.Put("/admin/realms/{id}", updateRealm)
		r.Delete("/admin/realms/{id}", deleteRealm)

		r.Post("/admin/realms", addRealm)
		r.Put("/admin/users/limits", updateUserLimits)

		r.Get("/admin/ssh-keys/global", getGlobalSSHKeys)
		r.Post("/admin/ssh-keys/global", addGlobalSSHKey)
		r.Delete("/admin/ssh-keys/global/{id}", deleteGlobalSSHKey)

		r.Get("/admin/port-forwards", listAllPortForwards)
		r.Put("/admin/port-forwards/{id}", approvePortForward)
	})

	// Internal routes
	internalRouter := chi.NewRouter()
	internalRouter.Group(func(r chi.Router) {
		r.Use(auth.AuthMiddleware(c.InternalSecret))

		r.Get("/net", internalListNets)

		r.Get("/vpn/wireguard", internalWireguardPeers)

		r.Get("/user", internalListUsers)

		r.Get("/port-forwards", internalListProtForwards)
	})

	publicRouter.Mount("/api", apiRouter)
	privateRouter.Mount("/internal", internalRouter)
	privateRouter.Mount("/metrics", promhttp.Handler())

	publicRouter.Get("/*", frontHandler(c.FrontFS))

	return nil
}

func ListenAndServe() chan error {
	if publicRouter == nil {
		panic("Router not initialized")
	}

	if privateRouter == nil {
		panic("Router not initialized")
	}

	c := make(chan error, 1)

	go func() {
		logger.Info("Public router listening", "bind", publicServer.Addr)

		err := publicServer.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("public server error", "err", err)

			c <- err
		}
	}()

	go func() {
		logger.Info("Private router listening", "bind", privateServer.Addr)

		err := privateServer.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("private server error", "err", err)

			c <- err
		}
	}()

	return c
}

func Shutdown(publicServerCtx, privateServerCtx context.Context) error {
	c := make(chan error, 2)

	go func() {
		logger.Info("Shutting down public server...")

		err := publicServer.Shutdown(publicServerCtx)
		if err != nil {
			logger.Error("public server shutdown failed", "err", err)
		} else {
			logger.Info("public server shut down")
		}

		c <- err
	}()

	go func() {
		logger.Info("Shutting down private server...")

		err := privateServer.Shutdown(privateServerCtx)
		if err != nil {
			logger.Error("private server shutdown failed", "err", err)
		} else {
			logger.Info("private server shut down")
		}

		c <- err
	}()

	return errors.Join(<-c, <-c)
}

func routeRoot(w http.ResponseWriter, _ *http.Request) {
	_, err := w.Write([]byte("Welcome to the Sasso API!"))
	if err != nil {
		logger.Error("writing response", "err", err)
		http.Error(w, "internal Server Error", http.StatusInternalServerError)
	}
}

func frontHandler(uiFS fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path[1:]
		if p == "" || p == "static" || p == "static/" {
			p = "index.html"
		}

		f, err := fs.ReadFile(uiFS, p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
				// If the file does not exists it could be a route that the SPA router
				// would catch. We serve the index.html instead
				f, err = fs.ReadFile(uiFS, "index.html")
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						http.Error(w, "", http.StatusNotFound)
					} else {
						logger.Error("reading index.html", "err", err)
						http.Error(w, "", http.StatusInternalServerError)
					}

					return
				}

				w.Header().Set("Content-Type", "text/html")

				_, err = w.Write(f)
				if err != nil {
					logger.Error("writing response", "err", err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				}

				return
			}

			logger.Error("reading file", "path", p, "err", err)
			http.Error(w, "", http.StatusInternalServerError)

			return
		}

		w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(p)))

		_, err = w.Write(f)
		if err != nil {
			logger.Error("writing response", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)

			return
		}
	}
}

// clientIPMiddleware reads the client IP from X-Forwarded-For only when the
// TCP peer is one of the trusted proxies, otherwise from the TCP peer
func clientIPMiddleware(trustedProxies []string) func(http.Handler) http.Handler {
	if len(trustedProxies) > 0 {
		return middleware.ClientIPFromXFF(trustedProxies...)
	}

	return middleware.ClientIPFromRemoteAddr
}

const (
	minSecretLength      = 32
	sampleInternalSecret = "change-me-to-a-random-value-of-at-least-32-bytes"
)

func checkConfig(c Config) error {
	if len(c.Key) < minSecretLength {
		return fmt.Errorf("api key must be at least %d bytes", minSecretLength)
	}

	if len(c.InternalSecret) < minSecretLength || c.InternalSecret == sampleInternalSecret {
		return fmt.Errorf("internal secret must be at least %d bytes and not the sample value", minSecretLength)
	}

	if err := checkServerConfig("public", c.PublicServer); err != nil {
		return err
	}

	if err := checkServerConfig("private", c.PrivateServer); err != nil {
		return err
	}

	if err := checkPortForwardsConfig(c.PortForwards); err != nil {
		return err
	}

	if err := checkLimitsConfig(c.Limits); err != nil {
		return err
	}

	if err := checkWireguardConfig(c.Wireguard, c.Network); err != nil {
		return err
	}

	return nil
}

// checkServerConfig checks the config of the public or the private server,
// name is used in the error message
func checkServerConfig(name string, c config.Server) error {
	if c.Bind == "" {
		return fmt.Errorf("%s server bind address cannot be empty", name)
	}

	for _, p := range c.TrustedProxies {
		if _, err := netip.ParsePrefix(p); err != nil {
			return fmt.Errorf("%s server trusted proxy %q is not a valid CIDR prefix: %w", name, p, err)
		}
	}

	return nil
}

func checkPortForwardsConfig(c config.PortForwards) error {
	if c.PublicIP == "" {
		return errors.New("port forwards public IP cannot be empty")
	}

	if c.MinPort > c.MaxPort {
		return errors.New("port forwards min port cannot be greater than max port")
	}

	if c.MinPort == 0 || c.MaxPort == 0 {
		return errors.New("port forwards min and max port cannot be zero")
	}

	if c.MaxPort-c.MinPort < 10 {
		return errors.New("port forwards range must be at least 10 ports")
	}

	return nil
}

func checkLimitsConfig(c config.Limits) error {
	if c.MaxGroupsPerUser == 0 {
		return errors.New("limits max groups per user cannot be zero")
	}

	if c.MaxWireguardProfilesPerUser == 0 {
		return errors.New("limits max wireguard profiles per user cannot be zero")
	}

	if c.MaxPendingInvitationsPerUser == 0 {
		return errors.New("limits max pending invitations per user cannot be zero")
	}

	if c.MaxSSHKeysPerUser == 0 {
		return errors.New("limits max ssh keys per user cannot be zero")
	}

	if c.MaxTelegramBotsPerUser == 0 {
		return errors.New("limits max telegram bots per user cannot be zero")
	}

	return nil
}

// setWireguardVars sets wireguardConfig, with the listen port defaulting to the
// port of the endpoint, and vpnServiceAddress
func setWireguardVars(c config.Wireguard) error {
	wireguardConfig = c

	if wireguardConfig.ListenPort == 0 {
		_, port, err := net.SplitHostPort(wireguardConfig.Endpoint)
		if err != nil {
			return fmt.Errorf("wireguard endpoint %q is not in the host:port form: %w", wireguardConfig.Endpoint, err)
		}

		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return fmt.Errorf("wireguard endpoint %q has an invalid port: %w", wireguardConfig.Endpoint, err)
		}

		wireguardConfig.ListenPort = uint16(p)
	}

	vpnSubnet, err := ipaddr.NewIPAddressString(wireguardConfig.VPNSubnet).ToAddress()
	if err != nil || vpnSubnet == nil {
		return fmt.Errorf("wireguard vpn subnet %q is not valid: %w", wireguardConfig.VPNSubnet, err)
	}

	vpnServiceAddress = vpnSubnet.GetUpper().Increment(-1).String()

	return nil
}

// The network config is only used to check that the subnets do not overlap
func checkWireguardConfig(c config.Wireguard, n config.Network) error {
	publicKey, err := base64.StdEncoding.DecodeString(c.PublicKey)
	if err != nil || len(publicKey) != 32 {
		return fmt.Errorf("wireguard public key %q is not a base64 encoded 32 byte key", c.PublicKey)
	}

	host, port, err := net.SplitHostPort(c.Endpoint)
	if err != nil {
		return fmt.Errorf("wireguard endpoint %q is not in the host:port form: %w", c.Endpoint, err)
	}

	if host == "" {
		return fmt.Errorf("wireguard endpoint %q has an empty host", c.Endpoint)
	}

	if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
		return fmt.Errorf("wireguard endpoint %q has an invalid port", c.Endpoint)
	}

	vpnSubnet, err := ipaddr.NewIPAddressString(c.VPNSubnet).ToAddress()
	if err != nil || vpnSubnet == nil || !vpnSubnet.IsIPv4() || !vpnSubnet.IsPrefixBlock() {
		return fmt.Errorf("wireguard vpn subnet %q is not an IPv4 prefix like 10.253.0.0/24", c.VPNSubnet)
	}

	if vpnSubnet.GetPrefixLen().Len() > 29 {
		return fmt.Errorf("wireguard vpn subnet %q must have a prefix length of at most 29", c.VPNSubnet)
	}

	usableSubnet := ipaddr.NewIPAddressString(n.UsableSubnet).GetAddress()
	if usableSubnet != nil && vpnSubnet.Intersect(usableSubnet) != nil {
		return fmt.Errorf("wireguard vpn subnet %q overlaps the network usable subnet %q", c.VPNSubnet, n.UsableSubnet)
	}

	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"slices"
	"time"

	"samuelemusiani/sasso/internal"
	"samuelemusiani/sasso/internal/metrics"
	"samuelemusiani/sasso/router/config"
	"samuelemusiani/sasso/router/fw"
	"samuelemusiani/sasso/router/gateway"
)

func checkConfig(c config.Server) error {
	if c.Endpoint == "" {
		return errors.New("server endpoint cannot be empty")
	}

	if c.Secret == "" {
		return errors.New("server secret cannot be empty")
	}

	_, err := url.Parse(c.Endpoint)
	if err != nil {
		return errors.New("server endpoint is not a valid URL")
	}

	return nil
}

func worker(parentCtx context.Context, logger *slog.Logger, conf config.Server, gtw gateway.Gateway, firewall fw.Firewall) {
	logger.Info("Worker started")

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
			logger.Info("Worker stopped")

			return
		}

		// This worker takes care of two things:
		// 1. Nets (interfaces on the gateway)
		// 2. Port forwards (rules on the firewall)
		//
		// The server state is the wanted state, the host (gateway links and
		// firewall rules) is the current state. Each cycle fetches the server
		// state and reconciles the host to it. Nets and port forwards are
		// independent: if one of them cannot be fetched from the server, that
		// part of the host is left untouched and the other is still applied.
		failed = false

		// ----- nets -----

		nets, err := internal.FetchNets(parentCtx, conf.Endpoint, conf.Secret)
		if err != nil {
			logger.Error("failed to get nets from main server", "error", err)
			metrics.Error("nets", metrics.StageFetch)

			failed = true
		} else {
			// The server allocates the addresses when a net is created, so they
			// should never be empty. A net without them cannot be configured, so
			// it is skipped.
			fetched := len(nets)
			nets = slices.DeleteFunc(nets, func(n internal.Net) bool {
				if n.Subnet == "" || n.Gateway == "" {
					logger.Error("net from main server has empty addresses, skipping it", "vnet", n.Name)

					return true
				}

				return false
			})
			metrics.SetInvalid("net", fetched-len(nets))

			err = applyNetsToGateway(logger, gtw, nets)
			if err != nil {
				logger.Error("failed to apply nets to gateway", "error", err)
				metrics.Error("nets", metrics.StageApply)

				failed = true
			} else {
				metrics.Success("nets")
			}
		}

		// ----- port forwards -----

		portForwards, err := internal.FetchPortForwards(parentCtx, conf.Endpoint, conf.Secret)
		if err != nil {
			logger.Error("failed to get port forwards from main server", "error", err)
			metrics.Error("port_forwards", metrics.StageFetch)

			failed = true
		} else {
			err = applyPortForwardsToFirewall(logger, firewall, portForwards)
			if err != nil {
				logger.Error("failed to apply port forwards to firewall", "error", err)
				metrics.Error("port_forwards", metrics.StageApply)

				failed = true
			} else {
				metrics.Success("port_forwards")
			}
		}
	}
}

// applyNetsToGateway applies the nets passed to the gateway. It takes the
// current status of the gateway and deletes the interfaces that are not
// present in the nets slice and creates new interfaces.
func applyNetsToGateway(logger *slog.Logger, gtw gateway.Gateway, nets []internal.Net) error {
	gtwInterfaces, err := gtw.GetAllInterfaces()
	if err != nil {
		return fmt.Errorf("failed to get all interfaces from gateway: %w", err)
	}

	metrics.SetHost("interface", len(gtwInterfaces))

	netsMap := make(map[uint32]internal.Net)
	for _, n := range nets {
		netsMap[n.Tag] = n
	}

	gtwInterfacesMap := make(map[uint32]*gateway.Interface)
	for _, i := range gtwInterfaces {
		gtwInterfacesMap[i.VNetID] = i
	}

	// delete interfaces not present in nets slice
	for _, iface := range gtwInterfaces {
		if _, ok := netsMap[iface.VNetID]; ok {
			continue
		}

		err = gtw.RemoveInterface(iface.LocalID)
		if err != nil {
			return fmt.Errorf("failed to remove interface from gateway: %w", err)
		}

		logger.Info("Removed interface from gateway", "name", iface.FirewallInterfaceName)
		metrics.Change("interface", metrics.ActionRemove)
	}

	// create interfaces present in nets slice but not in gateway
	for _, n := range nets {
		if _, ok := gtwInterfacesMap[n.Tag]; ok {
			continue
		}

		_, err := gtw.NewInterface(n.Name, n.Tag, n.Subnet, n.Gateway)
		if err != nil {
			return fmt.Errorf("failed to create new interface on gateway: %w", err)
		}

		logger.Info("Created new interface on gateway", "name", n.Name)
		metrics.Change("interface", metrics.ActionAdd)
	}

	// verify interfaces that are present in both slices
	for _, n := range nets {
		iface, ok := gtwInterfacesMap[n.Tag]
		if !ok {
			continue
		}

		// Compare the link with the net from the main server, not with what
		// GetAllInterfaces read from the link itself
		ok, err := gtw.VerifyInterface(&gateway.Interface{
			LocalID:               iface.LocalID,
			VNet:                  n.Name,
			VNetID:                n.Tag,
			Subnet:                n.Subnet,
			RouterIP:              n.Gateway,
			FirewallInterfaceName: iface.FirewallInterfaceName,
		})
		if err != nil {
			return fmt.Errorf("failed to verify interface on gateway: %w", err)
		}

		if ok {
			continue
		}

		logger.Error("interface on gateway is not consistent with net from main server, recreating it", "vnet", n.Name)

		err = gtw.RemoveInterface(iface.LocalID)
		if err != nil {
			return fmt.Errorf("failed to remove interface from gateway: %w", err)
		}

		logger.Info("Removed inconsistent interface from gateway", "name", iface.FirewallInterfaceName)

		_, err = gtw.NewInterface(n.Name, n.Tag, n.Subnet, n.Gateway)
		if err != nil {
			return fmt.Errorf("failed to create new interface on gateway: %w", err)
		}

		metrics.Change("interface", metrics.ActionFix)
	}

	return nil
}

// applyPortForwardsToFirewall applies the port forwards passed to the firewall.
// It takes the current status of the firewall and deletes the port forwards
// that are not present in the port forwards slice and creates new port forwards.
// A rule that cannot be removed, added or verified does not stop the others:
// the errors are returned joined at the end.
func applyPortForwardsToFirewall(logger *slog.Logger, firewall fw.Firewall, wantedRules []internal.PortForward) error {
	fetched := len(wantedRules)
	wantedRules = slices.DeleteFunc(slices.Clone(wantedRules), func(pf internal.PortForward) bool {
		ip, err := netip.ParseAddr(pf.DestIP)
		if err != nil || !ip.Is4() {
			logger.Error("port forward from main server has an invalid destination IP, skipping it", "id", pf.ID, "dest_ip", pf.DestIP)

			return true
		}

		return false
	})
	metrics.SetInvalid("port_forward", fetched-len(wantedRules))

	currentRules, err := firewall.PortForwardRules()
	if err != nil {
		return fmt.Errorf("failed to get port forward rules from firewall: %w", err)
	}

	metrics.SetHost("port_forward", len(currentRules))

	formatRule := func(r fw.Rule) string {
		return fmt.Sprintf("%d-%s-%d", r.OutPort, r.DestIP, r.DestPort)
	}

	currentRulesMap := make(map[string]fw.Rule)
	for _, r := range currentRules {
		currentRulesMap[formatRule(r)] = r
	}

	wantedRulesMap := make(map[string]internal.PortForward)
	for _, pf := range wantedRules {
		wantedRulesMap[formatRule(fw.Rule{
			OutPort:  pf.OutPort,
			DestIP:   pf.DestIP,
			DestPort: pf.DestPort,
		})] = pf
	}

	var errs []error

	// Delete port forwards not present in pfs slice
	for _, r := range currentRules {
		if _, ok := wantedRulesMap[formatRule(r)]; ok {
			continue
		}

		err = firewall.RemovePortForwardRule(r)
		if err != nil {
			logger.Error("failed to remove port forward rule from firewall", "rule", r, "error", err)
			errs = append(errs, fmt.Errorf("failed to remove port forward rule from firewall: %w", err))

			continue
		}

		metrics.Change("port_forward", metrics.ActionRemove)
	}

	// Create port forwards present in pfs slice but not in firewall
	for _, pf := range wantedRules {
		r := fw.Rule{
			OutPort:  pf.OutPort,
			DestIP:   pf.DestIP,
			DestPort: pf.DestPort,
		}

		if _, ok := currentRulesMap[formatRule(r)]; ok {
			continue
		}

		err = firewall.AddPortForwardRule(r)
		if err != nil {
			logger.Error("failed to add port forward rule to firewall", "rule", r, "error", err)
			errs = append(errs, fmt.Errorf("failed to add port forward rule to firewall: %w", err))

			continue
		}

		metrics.Change("port_forward", metrics.ActionAdd)
	}

	// Verify port forwards that are present in both slices
	for _, pf := range wantedRules {
		r := fw.Rule{
			OutPort:  pf.OutPort,
			DestIP:   pf.DestIP,
			DestPort: pf.DestPort,
		}

		currentRule, ok := currentRulesMap[formatRule(r)]
		if !ok {
			continue
		}

		ok, err := firewall.VerifyPortForwardRule(currentRule)
		if err != nil {
			logger.Error("failed to verify port forward rule on firewall", "rule", r, "error", err)
			errs = append(errs, fmt.Errorf("failed to verify port forward rule on firewall: %w", err))

			continue
		}

		if ok {
			continue
		}

		logger.Error("port forward rule on firewall is not consistent with port forward from main server, recreating it", "rule", r)

		err = firewall.RemovePortForwardRule(currentRule)
		if err != nil {
			logger.Error("failed to remove port forward rule from firewall", "rule", currentRule, "error", err)
			errs = append(errs, fmt.Errorf("failed to remove port forward rule from firewall: %w", err))

			continue
		}

		err = firewall.AddPortForwardRule(r)
		if err != nil {
			logger.Error("failed to add port forward rule to firewall", "rule", r, "error", err)
			errs = append(errs, fmt.Errorf("failed to add port forward rule to firewall: %w", err))

			continue
		}

		metrics.Change("port_forward", metrics.ActionFix)
	}

	return errors.Join(errs...)
}

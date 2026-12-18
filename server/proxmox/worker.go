package proxmox

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"samuelemusiani/sasso/server/db"
)

func Worker(ctx context.Context) {
	select {
	case <-ctx.Done():
		logger.Info("Proxmox worker shutting down")

		return
	case <-time.After(10 * time.Second):
		// Just a small delay to let other components start
	}

	logger.Info("Proxmox worker started")

	go objectCounterWorker(ctx)

	var (
		timeToWait time.Duration
		elapsed    time.Duration
	)

	for {
		if !isProxmoxReachable {
			timeToWait = 20 * time.Second
		} else {
			if elapsed < 10*time.Second {
				timeToWait = 10*time.Second - elapsed
			} else {
				timeToWait = 1
			}
		}

		// Handle graceful shutdown at the start of each cycle
		select {
		case <-time.After(timeToWait):
		case <-ctx.Done():
			logger.Info("Proxmox worker shutting down")

			return
		}

		if !isProxmoxReachable {
			continue
		}

		now := time.Now()

		cluster, err := getProxmoxCluster(ctx, client)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("failed to get Proxmox cluster in main worker", "error", err)

			continue
		}

		workerStepDurationObserve("create_vnets", func() { createVNets(ctx, cluster) })
		workerStepDurationObserve("delete_vnets", func() { deleteVNets(ctx, cluster) })
		workerStepDurationObserve("configure_vnets", func() { configureVNets(ctx, cluster) })
		workerStepDurationObserve("update_vnets", func() { updateVNets(ctx, cluster) })

		workerStepDurationObserve("create_vms", func() { createVMs(ctx, cluster) })
		workerStepDurationObserve("update_vms", func() { updateVMs(ctx, cluster) })

		workerStepDurationObserve("lifetime_vms", func() { enforceVMLifetimes(ctx) })

		vmNodes, err := mapVMIDToProxmoxNodes(ctx, cluster)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("failed to map VMID to Proxmox nodes", "error", err)

			continue
		}

		workerStepDurationObserve("delete_vms", func() { deleteVMs(ctx, vmNodes) })
		workerStepDurationObserve("configure_ssh_keys", func() { configureSSHKeys(ctx, vmNodes) })
		workerStepDurationObserve("configure_vms", func() { configureVMs(ctx, vmNodes) })

		workerStepDurationObserve("delete_interfaces", func() { deleteInterfaces(ctx, vmNodes) })
		workerStepDurationObserve("create_interfaces", func() { createInterfaces(ctx, vmNodes) })
		workerStepDurationObserve("configure_interfaces", func() { configureInterfaces(ctx, vmNodes) })

		workerStepDurationObserve("delete_backups", func() { processBackupRequests(ctx, vmNodes, BackupRequestTypeDelete, applyBackupDelete) })
		workerStepDurationObserve("restore_backups", func() { processBackupRequests(ctx, vmNodes, BackupRequestTypeRestore, applyBackupRestore) })
		workerStepDurationObserve("create_backups", func() { processBackupRequests(ctx, vmNodes, BackupRequestTypeCreate, applyBackupCreate) })

		elapsed = time.Since(now)
		workerCycleDuration.Observe(elapsed.Seconds())
		workerLastCycle.SetToCurrentTime()
	}
}

// objectCounterWorker is a worker that periodically counts the number of VMs,
// interfaces, VNets and port forwards in the database and updates the
// corresponding prometheus metrics.
func objectCounterWorker(ctx context.Context) {
	logger.Info("Proxmox object counter worker started")

	for {
		select {
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
			logger.Info("Proxmox object counter worker shutting down")

			return
		}

		objectCountHelper()
	}
}

func objectCountHelper() {
	vmsCount, err := db.CountVMsWithStates()
	if err != nil {
		logger.Error("failed to count VMs in DB", "error", err)
	} else {
		setStatusCounts(vmsGauge, vmsCount, AllVMStates)
	}

	interfacesCount, err := db.CountInterfacesWithStates()
	if err != nil {
		logger.Error("failed to count interfaces in DB", "error", err)
	} else {
		setStatusCounts(interfacesGauge, interfacesCount, AllInterfaceStates)
	}

	netsCount, err := db.CountNetsWithStates()
	if err != nil {
		logger.Error("failed to count VNets in DB", "error", err)
	} else {
		setStatusCounts(vnetsGauge, netsCount, AllNetStates)
	}

	countPortFowards, err := db.CountPortForwardsWithStates()
	if err != nil {
		logger.Error("failed to count port forwards in DB", "error", err)
	} else {
		approvedCount, notApprovedCount := int64(0), int64(0)

		for _, pfc := range countPortFowards {
			switch pfc.Status {
			case "false":
				notApprovedCount = pfc.Count
			case "true":
				approvedCount = pfc.Count
			}
		}

		portForwardsGauge.WithLabelValues("approved").Set(float64(approvedCount))
		portForwardsGauge.WithLabelValues("not_approved").Set(float64(notApprovedCount))
	}
}

// setStatusCounts sets g to counts. The DB does not report statuses with no
// objects, so every status in all missing from counts is set to 0.
func setStatusCounts[S ~string](g *prometheus.GaugeVec, counts []db.StatusCount, all []S) {
	for _, c := range counts {
		g.WithLabelValues(c.Status).Set(float64(c.Count))
	}

	for _, status := range all {
		if !slices.ContainsFunc(counts, func(c db.StatusCount) bool { return c.Status == string(status) }) {
			g.WithLabelValues(string(status)).Set(0)
		}
	}
}

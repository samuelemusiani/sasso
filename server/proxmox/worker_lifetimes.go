package proxmox

import (
	"context"
	"slices"
	"time"

	"samuelemusiani/sasso/server/db"
	"samuelemusiani/sasso/server/notify"
)

// Last time a VM failed to change status. This is used in the
// enforceVMLifetimes function
var vmFailedChangeStatus = make(map[uint64]time.Time)

func enforceVMLifetimes(parentCtx context.Context) {
	if parentCtx.Err() != nil {
		return
	}

	t := time.Now().AddDate(0, 3, 0) // 3 months from now

	vms, err := db.GetVMsWithLifetimesLessThanAndStatusIN(t, []string{
		string(VMStatusRunning),
		string(VMStatusStopped),
		string(VMStatusPaused),
	})
	if err != nil {
		logger.Error("failed to get VMs with lifetimes less than", "time", t, "error", err)

		return
	}

	fn := func(n int64) func(not db.VMExpirationNotification) bool {
		return func(not db.VMExpirationNotification) bool {
			return int64(not.DaysBefore) == n
		}
	}

	for _, v := range vms {
		notifications, err := db.GetVMExpirationNotifications(v.ID, v.LifeTime)
		if err != nil {
			logger.Error("failed to get VM expiration notifications for VM", "vmid", v.ID, "error", err)

			continue
		}

		switch {
		case v.LifeTime.Before(time.Now().Add(-7 * 24 * time.Hour)):
			// The VM expired more than 7 days ago, we delete it
			updated, err := db.UpdateVMStatusIfLifeTime(v.ID, v.LifeTime, string(VMStatusPreDeleting))
			if err != nil {
				logger.Error("failed to delete expired VM", "vmid", v.ID, "error", err)

				continue
			}

			if !updated {
				continue
			}

			err = notifyVMOwner(&v, notify.SendVMEliminatedNotification, notify.SendVMEliminatedNotificationToGroup)
			if err != nil {
				logger.Error("failed to send VM eliminated notification", "vmid", v.ID, "error", err)
			}
		case v.LifeTime.Before(time.Now()) && !slices.ContainsFunc(notifications, fn(0)):
			if v.Status == string(VMStatusStopped) {
				err = notifyVMOwner(&v, notify.SendLifetimeOfVMExpired, notify.SendLifetimeOfVMExpiredToGroup)
				if err != nil {
					logger.Error("failed to send VM stopped notification", "vmid", v.ID, "error", err)
				}

				// We use the 0 days_before to indicate that the VM has expired
				_, err = db.NewVMExpirationNotification(v.ID, 0, v.LifeTime)
				if err != nil {
					logger.Error("failed to create VM expiration notification", "vmid", v.ID, "days_before", 0, "error", err)
				}

				continue
			}

			lastTimeFailed, exists := vmFailedChangeStatus[v.ID]
			if exists && lastTimeFailed.After(time.Now().Add(-time.Hour)) {
				// We failed to stop the VM less than an hour ago, we skip it
				continue
			}

			// The VM expired, but less than 7 days ago, we send the last notification
			// and stop the VM if it is running
			if v.Status != string(VMStatusStopped) {
				current, err := db.GetVMByID(v.ID)
				if err != nil || !current.LifeTime.Equal(v.LifeTime) {
					continue
				}

				err = changeVMStatusBypass(parentCtx, v.ID, "stop")
				if err != nil {
					vmFailedChangeStatus[v.ID] = time.Now()
					logger.Error("failed to stop expired VM", "vmid", v.ID, "error", err)

					continue
				}
			}

			err = notifyVMOwner(&v, notify.SendVMStoppedNotification, notify.SendVMStoppedNotificationToGroup)
			if err != nil {
				logger.Error("failed to send VM stopped notification", "vmid", v.ID, "error", err)
			}

			// We use the 0 days_before to indicate that the VM has expired
			_, err = db.NewVMExpirationNotification(v.ID, 0, v.LifeTime)
			if err != nil {
				logger.Error("failed to create VM expiration notification", "vmid", v.ID, "days_before", 0, "error", err)
			}
		default:
			for _, i := range []int64{1, 2, 4, 7, 15, 30, 60, 90} {
				if slices.ContainsFunc(notifications, fn(i)) {
					break
				}

				if v.LifeTime.Before(time.Now().AddDate(0, 0, int(i))) && v.LifeTime.After(v.CreatedAt.AddDate(0, 0, int(i))) {
					// Send notification for i day before expiration
					err = notifyVMOwner(&v,
						func(id uint, name string) error {
							return notify.SendVMExpirationNotification(id, name, int(i))
						},
						func(id uint, name string) error {
							return notify.SendVMExpirationNotificationToGroup(id, name, int(i))
						})
					if err != nil {
						logger.Error("failed to send VM expiration notification", "vmid", v.ID, "days_before", i, "error", err)

						continue
					}

					_, err = db.NewVMExpirationNotification(v.ID, uint(i), v.LifeTime)
					if err != nil {
						logger.Error("failed to create VM expiration notification", "vmid", v.ID, "days_before", i, "error", err)
					}

					break
				}
			}
		}
	}
}

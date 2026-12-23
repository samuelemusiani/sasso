package notify

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/wneessen/go-mail"
	"samuelemusiani/sasso/server/config"
	"samuelemusiani/sasso/server/db"
)

const (
	channelEmail    = "email"
	channelTelegram = "telegram"
)

var (
	logger *slog.Logger

	conf config.Notifications

	// nil when email notifications are disabled
	emailClient *mail.Client
)

// preferences returns whether the user with settings s wants a kind of
// notification by email and by Telegram.
type preferences func(s *db.Setting) (byMail, byTelegram bool)

func Init(l *slog.Logger, c config.Notifications) error {
	logger = l

	if !c.Enabled {
		logger.Info("Notifications are disabled")

		return nil
	}

	if err := checkConfig(c); err != nil {
		return err
	}

	conf = c

	if !c.Email.Enabled {
		logger.Info("Email notifications are disabled")

		return nil
	}

	var err error

	emailClient, err = mail.NewClient(c.Email.SMTPServer, mail.WithSMTPAuth(mail.SMTPAuthPlain), mail.WithUsername(c.Email.Username), mail.WithPassword(c.Email.Password), mail.WithSSL(), mail.WithPort(465))
	if err != nil {
		return fmt.Errorf("failed to create mail client: %w", err)
	}

	return nil
}

// enqueue queues the notification for each user, on the channels the user
// wants it on.
func enqueue(userIDs []uint, prefs preferences, subject, body string) error {
	if !conf.Enabled {
		return nil
	}

	var (
		ntfs []db.Notification
		errs []error
	)

	newNotification := func(userID uint, channel string) db.Notification {
		return db.Notification{UserID: userID, Channel: channel, Subject: subject, Body: body, Status: db.NotificationStatusPending}
	}

	for _, userID := range userIDs {
		s, err := db.GetSettingsByUserID(userID)
		if err != nil {
			errs = append(errs, fmt.Errorf("user %d: %w", userID, err))

			continue
		}

		byMail, byTelegram := prefs(s)
		if byMail && emailClient != nil {
			ntfs = append(ntfs, newNotification(userID, channelEmail))
		}

		if !byTelegram {
			continue
		}

		bots, err := db.GetEnabledTelegramBotsByUserID(userID)
		if err != nil {
			errs = append(errs, fmt.Errorf("user %d: %w", userID, err))

			continue
		}

		if len(bots) > 0 {
			ntfs = append(ntfs, newNotification(userID, channelTelegram))
		}
	}

	if err := db.InsertNotifications(ntfs); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

// notifyOwner queues the notification for the user ownerID, or for every
// member of the group ownerID.
func notifyOwner(ownerType string, ownerID uint, prefs preferences, subject, body string) error {
	userIDs := []uint{ownerID}

	if ownerType == "Group" {
		var err error

		userIDs, err = db.GetUserIDsByGroupID(ownerID)
		if err != nil {
			return err
		}
	}

	return enqueue(userIDs, prefs, subject, body)
}

func SendPortForwardNotification(pf *db.PortForward) error {
	t := `Your port forwarding request has been %s!
Outside port: %d
Destination port: %d
Destination IP: %s
`

	body := fmt.Sprintf(t, map[bool]string{true: "approved", false: "disabled"}[pf.Approved], pf.OutPort, pf.DestPort, pf.DestIP)

	return notifyOwner(pf.OwnerType, pf.OwnerID, func(s *db.Setting) (bool, bool) {
		return s.MailPortForwardNotification, s.TelegramPortForwardNotification
	}, "Port Forwarding Status Update", body)
}

func SendVMStatusUpdateNotification(v *db.VM, status string) error {
	t := `Your VM "%s" status has changed to: %s

The status was not changed by you but by an external event.
If the status is "unknown" please contact an administrator.
`

	return notifyOwner(v.OwnerType, v.OwnerID, func(s *db.Setting) (bool, bool) {
		return s.MailVMStatusUpdateNotification, s.TelegramVMStatusUpdateNotification
	}, "VM Status Update", fmt.Sprintf(t, v.Name, status))
}

// SendGlobalSSHKeysChangeNotification notifies every user but the local
// admin, which has no real email address.
func SendGlobalSSHKeysChangeNotification() error {
	users, err := db.GetAllUsers()
	if err != nil {
		return err
	}

	admin, err := db.GetLocalAdmin()
	if err != nil {
		return err
	}

	userIDs := make([]uint, 0, len(users))

	for _, u := range users {
		if u.ID != admin.ID {
			userIDs = append(userIDs, u.ID)
		}
	}

	t := `The global SSH keys have been changed.
This means that if you had VMs with public keys included the VMs public key signature is changed.
At the next reboot you will probably get a warning from your SSH client about the host key being changed.
`

	return enqueue(userIDs, func(s *db.Setting) (bool, bool) {
		return s.MailGlobalSSHKeysChangeNotification, s.TelegramGlobalSSHKeysChangeNotification
	}, "Global SSH Keys Changed", t)
}

func SendVMExpirationNotification(v *db.VM, daysLeft int) error {
	t := `Your VM "%s" is going to expire in less than %d days.
After the expiration date the VM will be deleted and all data will be lost.
To extend the lifetime of your VM please login and extend it.
`

	return notifyOwner(v.OwnerType, v.OwnerID, func(s *db.Setting) (bool, bool) {
		return s.MailVMExpirationNotification, s.TelegramVMExpirationNotification
	}, "VM Expiration Warning", fmt.Sprintf(t, v.Name, daysLeft))
}

func SendVMEliminatedNotification(v *db.VM) error {
	t := `Your VM "%s" has been deleted. Its lifetime has expired.
If you want to keep using our services please create a new VM.
`

	return notifyOwner(v.OwnerType, v.OwnerID, func(s *db.Setting) (bool, bool) {
		return s.MailVMEliminatedNotification, s.TelegramVMEliminatedNotification
	}, "VM Deleted", fmt.Sprintf(t, v.Name))
}

func SendVMStoppedNotification(v *db.VM) error {
	t := `Your VM "%s" has been stopped because of lifetime expiration.
To use it again please login and extend its lifetime.
`

	return notifyOwner(v.OwnerType, v.OwnerID, func(s *db.Setting) (bool, bool) {
		return s.MailVMStoppedNotification, s.TelegramVMStoppedNotification
	}, "VM Stopped", fmt.Sprintf(t, v.Name))
}

func SendLifetimeOfVMExpiredNotification(v *db.VM) error {
	t := `The lifetime of your VM "%s" has expired.
To use it again please login and extend its lifetime.
`

	return notifyOwner(v.OwnerType, v.OwnerID, func(s *db.Setting) (bool, bool) {
		return s.MailLifetimeOfVMExpiredNotification, s.TelegramLifetimeOfVMExpiredNotification
	}, "VM Lifetime Expired", fmt.Sprintf(t, v.Name))
}

func SendSSHKeysChangedOnVMNotification(v *db.VM) error {
	t := `The SSH keys on the VM "%s" have been changed.
If this is a group VM it often means that one of the group members has changed
his SSH keys. On the next reboot you will probably get a warning from your SSH
client about the host key being changed.
`

	return notifyOwner(v.OwnerType, v.OwnerID, func(s *db.Setting) (bool, bool) {
		return s.MailSSHKeysChangedOnVMNotification, s.TelegramSSHKeysChangedOnVMNotification
	}, "VM SSH Keys Changed", fmt.Sprintf(t, v.Name))
}

func SendUserInvitation(userID uint, groupName, role string) error {
	t := `You have been invited to join the group "%s" with the role of "%s".
To accept the invitation please login to your account and navigate to the
groups section.
`

	return enqueue([]uint{userID}, func(s *db.Setting) (bool, bool) {
		return s.MailUserInvitationNotification, s.TelegramUserInvitationNotification
	}, "Group Invitation", fmt.Sprintf(t, groupName, role))
}

func SendUserRemovalFromGroupNotification(userID uint, groupName string) error {
	t := `You have been removed from the group "%s".`

	return enqueue([]uint{userID}, func(s *db.Setting) (bool, bool) {
		return s.MailUserRemovalFromGroupNotification, s.TelegramUserRemovalFromGroupNotification
	}, "Removed from Group", fmt.Sprintf(t, groupName))
}

func SendTestBotNotification(bot *db.TelegramBot, text string) error {
	_, err := sendTelegramMessage(bot, text)

	return err
}

func checkConfig(c config.Notifications) error {
	if c.RateLimits {
		if c.MaxPerDay <= 0 {
			return errors.New("notifications max per day must be greater than 0 when rate limits are enabled")
		}

		if c.MaxPerMinute <= 0 {
			return errors.New("notifications max per minute must be greater than 0 when rate limits are enabled")
		}

		if c.MaxPerUserPerDay <= 0 {
			return errors.New("notifications max per user per day must be greater than 0 when rate limits are enabled")
		}
	}

	if c.Email.Enabled {
		if c.Email.SMTPServer == "" {
			return errors.New("notifications SMTP server is empty")
		}

		if c.Email.Username == "" {
			return errors.New("notifications SMTP username is empty")
		}

		if c.Email.Password == "" {
			return errors.New("notifications SMTP password is empty")
		}
	}

	return nil
}

package db

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

const (
	NotificationStatusPending = "pending"
	NotificationStatusSent    = "sent"
	NotificationStatusFailed  = "failed"
	NotificationStatusExpired = "expired"
)

// Notification is the delivery of a message to one user on one channel
// ("email" or "telegram").
type Notification struct {
	ID        uint `gorm:"primaryKey"`
	CreatedAt time.Time
	UpdatedAt time.Time

	Status  string `gorm:"not null"`
	Body    string `gorm:"type:text;not null"`
	Subject string `gorm:"type:varchar(255);not null"`
	Channel string `gorm:"not null"`

	Attempts uint `gorm:"not null"`
	SentAt   *time.Time

	UserID uint `gorm:"not null"`
}

func GetPendingNotifications() ([]Notification, error) {
	var notifs []Notification
	if err := db.Where("status = ?", NotificationStatusPending).Order("id").Find(&notifs).Error; err != nil {
		return nil, fmt.Errorf("failed to get pending notifications: %w", err)
	}

	return notifs, nil
}

// GetNotificationsSentSince returns the user and the sending time of the
// notifications sent after t.
func GetNotificationsSentSince(t time.Time) ([]Notification, error) {
	var notifs []Notification
	if err := db.Select("user_id", "sent_at").Where("sent_at > ?", t).Find(&notifs).Error; err != nil {
		return nil, fmt.Errorf("failed to get sent notifications: %w", err)
	}

	return notifs, nil
}

// UpdateNotificationStatus sets the status and the attempts of a notification,
// and its sending time when status is sent.
func UpdateNotificationStatus(id uint, status string, attempts uint) error {
	values := map[string]any{"status": status, "attempts": attempts}
	if status == NotificationStatusSent {
		values["sent_at"] = time.Now()
	}

	if err := db.Model(&Notification{}).Where("id = ?", id).Updates(values).Error; err != nil {
		return fmt.Errorf("failed to update notification status: %w", err)
	}

	return nil
}

func InsertNotifications(ntfs []Notification) error {
	if len(ntfs) == 0 {
		return nil
	}

	if err := db.Create(&ntfs).Error; err != nil {
		return fmt.Errorf("failed to insert notifications: %w", err)
	}

	return nil
}

type TelegramBot struct {
	ID        uint `gorm:"primaryKey"`
	CreatedAt time.Time
	UpdatedAt time.Time
	Name      string `gorm:"type:varchar(255);not null"`
	Notes     string `gorm:"type:text"`
	Token     string `gorm:"type:varchar(255);not null"`
	ChatID    string `gorm:"type:varchar(255);not null"`
	UserID    uint   `gorm:"not null"`
	Enabled   bool   `gorm:"not null;default:true"`
}

func GetTelegramBotsByUserID(userID uint) ([]TelegramBot, error) {
	var bots []TelegramBot
	if err := db.Where("user_id = ?", userID).Find(&bots).Error; err != nil {
		return nil, fmt.Errorf("failed to get telegram bots by user ID: %w", err)
	}

	return bots, nil
}

func GetEnabledTelegramBotsByUserID(userID uint) ([]TelegramBot, error) {
	var bots []TelegramBot
	if err := db.Where("user_id = ? AND enabled = ?", userID, true).Find(&bots).Error; err != nil {
		return nil, fmt.Errorf("failed to get enabled telegram bots by user ID: %w", err)
	}

	return bots, nil
}

func CreateTelegramBot(name, notes, token, chatID string, userID, maxBots uint) error {
	bot := &TelegramBot{
		Name:   name,
		Notes:  notes,
		Token:  token,
		ChatID: chatID,
		UserID: userID,
	}

	return db.Transaction(func(tx *gorm.DB) error {
		err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", fmt.Sprintf("sasso:telegram-bots:%d", userID)).Error
		if err != nil {
			return fmt.Errorf("failed to lock telegram bots of user: %w", err)
		}

		var count int64

		err = tx.Model(&TelegramBot{}).Where("user_id = ?", userID).Count(&count).Error
		if err != nil {
			return fmt.Errorf("failed to count telegram bots of user: %w", err)
		}

		if count >= int64(maxBots) {
			return ErrInsufficientResources
		}

		if err := tx.Create(bot).Error; err != nil {
			return fmt.Errorf("failed to create telegram bot: %w", err)
		}

		return nil
	})
}

func DeleteTelegramBot(id uint, userID uint) error {
	err := db.Where("id = ? AND user_id = ?", id, userID).Delete(&TelegramBot{}).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}

		return fmt.Errorf("failed to delete telegram bot: %w", err)
	}

	return nil
}

func GetTelegramBotByID(id uint) (*TelegramBot, error) {
	var bot TelegramBot
	if err := db.Where("id = ?", id).First(&bot).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("failed to get telegram bot by ID: %w", err)
	}

	return &bot, nil
}

func ChangeTelegramBotEnabled(id uint, userID uint, enabled bool) error {
	if err := db.Model(&TelegramBot{}).Where("id = ? AND user_id = ?", id, userID).Update("enabled", enabled).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}

		return fmt.Errorf("failed to change telegram bot enabled status: %w", err)
	}

	return nil
}

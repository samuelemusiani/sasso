package db

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

type Notification struct {
	ID        uint `gorm:"primaryKey"`
	CreatedAt time.Time
	UpdatedAt time.Time

	Status  string `gorm:"not null;default:'pending','sent'"`
	Body    string `gorm:"type:text;not null"`
	Subject string `gorm:"type:varchar(255);not null"`

	Email    bool `gorm:"not null"`
	Telegram bool `gorm:"not null"`

	UserID uint `gorm:"not null"`
}

func initNotifications() error {
	if err := db.AutoMigrate(&Notification{}); err != nil {
		return fmt.Errorf("failed to migrate notifications table: %w", err)
	}

	logger.Debug("Notifications table migrated successfully")

	return nil
}

func GetPendingNotifications() ([]Notification, error) {
	var notifs []Notification
	if err := db.Where("status = ?", "pending").Order("id").Find(&notifs).Error; err != nil {
		return nil, fmt.Errorf("failed to get pending notifications: %w", err)
	}

	return notifs, nil
}

func SetNotificationAsSent(id uint) error {
	if err := db.Model(&Notification{ID: id}).Update("status", "sent").Error; err != nil {
		return fmt.Errorf("failed to set notification as sent: %w", err)
	}

	return nil
}

func InsertNotification(userID uint, subject, body string, mail, telegram bool) error {
	ntf := Notification{
		UserID:   userID,
		Subject:  subject,
		Body:     body,
		Email:    mail,
		Telegram: telegram,
		Status:   "pending",
	}

	if err := db.Create(&ntf).Error; err != nil {
		return fmt.Errorf("failed to insert notification: %w", err)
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

func initTelegramBots() error {
	if err := db.AutoMigrate(&TelegramBot{}); err != nil {
		return fmt.Errorf("failed to migrate telegram_bots table: %w", err)
	}

	logger.Debug("Telegram bots table migrated successfully")

	return nil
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

func GetUsersWithTelegramBots() ([]uint, error) {
	var userIDs []uint
	if err := db.Model(&TelegramBot{}).Where("enabled = ?", true).Distinct().Pluck("user_id", &userIDs).Error; err != nil {
		return nil, fmt.Errorf("failed to get users with telegram bots: %w", err)
	}

	return userIDs, nil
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

func CountNotifications(status string, email, telegram bool) (int64, error) {
	var count int64

	err := db.Model(&Notification{}).
		Where("status = ? AND email = ? AND telegram = ?", status, email, telegram).
		Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count notifications: %w", err)
	}

	return count, nil
}

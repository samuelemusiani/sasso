package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/wneessen/go-mail"
	"samuelemusiani/sasso/server/db"
)

const (
	telegramAPIURL = "https://api.telegram.org/bot"

	// A notification that keeps failing with errors not caused by its
	// recipient is given up after maxAttempts, or when older than maxAge.
	maxAttempts = 5
	maxAge      = 24 * time.Hour

	minPause = time.Minute
	maxPause = time.Hour
)

type telegramMessage struct {
	ChatID string `json:"chat_id"`
	Text   string `json:"text"`
}

// channelPause stops sending on a channel after a delivery error not caused by
// the recipient (no connectivity, provider down or over its quota), so that
// pending notifications wait instead of failing. Its length doubles at each
// such error and resets after a delivery.
type channelPause struct {
	until  time.Time
	length time.Duration
}

var pauses = map[string]*channelPause{channelEmail: {}, channelTelegram: {}}

// Delivery outcomes, the result label of notificationDeliveries
var results = map[string]string{
	db.NotificationStatusSent:    "success",
	db.NotificationStatusPending: "deferred",
	db.NotificationStatusFailed:  "failure",
	db.NotificationStatusExpired: "expired",
}

func Worker(ctx context.Context) {
	select {
	case <-ctx.Done():
		logger.Info("Notification worker shutting down before start")

		return
	case <-time.After(10 * time.Second):
		// Just a small delay to let other components start
	}

	logger.Info("Notification worker started")

	for channel := range pauses {
		for _, result := range results {
			notificationDeliveries.WithLabelValues(channel, result).Add(0)
		}

		notificationChannelPaused.WithLabelValues(channel).Set(0)
	}

	timeToWait := time.Second * 30

	for {
		select {
		case <-ctx.Done():
			logger.Info("Notification worker shutting down")

			return
		case <-time.After(timeToWait):
			logger.Debug("Checking for new notifications to send")
		}

		now := time.Now()

		sendNotifications()

		elapsed := time.Since(now)
		if elapsed < 30*time.Second {
			timeToWait = 30*time.Second - elapsed
		} else {
			timeToWait = 0
		}
	}
}

func sendNotifications() {
	ntfs, err := db.GetPendingNotifications()
	if err != nil {
		logger.Error("Failed to get pending notifications", "error", err)

		return
	}

	notificationsPending.Set(float64(len(ntfs)))

	now := time.Now()

	for channel, p := range pauses {
		paused := 0.0
		if now.Before(p.until) {
			paused = 1
		}

		notificationChannelPaused.WithLabelValues(channel).Set(paused)
	}

	// The rate limits are sliding windows over the notifications sent
	var sentLastMinute, sentLastDay uint

	sentByUser := map[uint]uint{}

	if conf.RateLimits {
		sent, err := db.GetNotificationsSentSince(now.Add(-24 * time.Hour))
		if err != nil {
			logger.Error("Failed to get sent notifications", "error", err)

			return
		}

		for _, n := range sent {
			sentLastDay++
			sentByUser[n.UserID]++

			if n.SentAt.After(now.Add(-time.Minute)) {
				sentLastMinute++
			}
		}
	}

	for _, n := range ntfs {
		if n.CreatedAt.Before(now.Add(-maxAge)) {
			notificationDeliveries.WithLabelValues(n.Channel, results[db.NotificationStatusExpired]).Inc()

			err := db.UpdateNotificationStatus(n.ID, db.NotificationStatusExpired, n.Attempts)
			if err != nil {
				logger.Error("Failed to expire notification", "notificationID", n.ID, "error", err)
			}

			continue
		}

		if time.Now().Before(pauses[n.Channel].until) {
			continue
		}

		if conf.RateLimits {
			// The notification stays pending until the recipient's budget
			// refills
			if sentByUser[n.UserID] >= conf.MaxPerUserPerDay {
				continue
			}

			if sentLastMinute >= conf.MaxPerMinute || sentLastDay >= conf.MaxPerDay {
				logger.Warn("Notification rate limit reached, waiting for the next cycle", "sentLastMinute", sentLastMinute, "sentLastDay", sentLastDay)

				return
			}
		}

		if deliver(&n) == db.NotificationStatusSent {
			sentLastMinute++
			sentLastDay++
			sentByUser[n.UserID]++
		}
	}
}

// deliver sends n, records the outcome and returns the new status of n.
func deliver(n *db.Notification) string {
	var (
		status string
		err    error
	)

	switch n.Channel {
	case channelEmail:
		status, err = sendEmail(n)
	case channelTelegram:
		status, err = sendTelegram(n)
	}

	attempts := n.Attempts + 1
	p := pauses[n.Channel]

	switch status {
	case db.NotificationStatusSent:
		p.length = 0
	case db.NotificationStatusPending:
		p.length = min(max(2*p.length, minPause), maxPause)
		p.until = time.Now().Add(p.length)

		notificationChannelPaused.WithLabelValues(n.Channel).Set(1)
		logger.Warn("Pausing notifications on channel after a delivery error", "channel", n.Channel, "for", p.length)

		if attempts >= maxAttempts {
			status = db.NotificationStatusFailed
		}
	}

	attrs := []any{"notificationID", n.ID, "userID", n.UserID, "channel", n.Channel, "attempt", attempts, "status", status, "error", err}

	switch {
	case err == nil:
	case status == db.NotificationStatusSent:
		logger.Warn("Notification delivered with errors", attrs...)
	default:
		logger.Error("Failed to deliver notification", attrs...)
	}

	notificationDeliveries.WithLabelValues(n.Channel, results[status]).Inc()

	err = db.UpdateNotificationStatus(n.ID, status, attempts)
	if err != nil {
		logger.Error("Failed to update notification status", "notificationID", n.ID, "status", status, "error", err)
	}

	return status
}

// sendEmail returns the status of n after a delivery attempt: pending if the
// error was not caused by the recipient.
func sendEmail(n *db.Notification) (string, error) {
	if emailClient == nil {
		return db.NotificationStatusFailed, errors.New("email notifications are disabled")
	}

	user, err := db.GetUserByID(n.UserID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.NotificationStatusFailed, err
		}

		return db.NotificationStatusPending, err
	}

	message := mail.NewMsg()
	if err := message.From(conf.Email.Username); err != nil {
		return db.NotificationStatusFailed, fmt.Errorf("invalid 'From' address: %w", err)
	}

	if err := message.To(user.Email); err != nil {
		return db.NotificationStatusFailed, fmt.Errorf("invalid 'To' address: %w", err)
	}

	message.Subject(n.Subject)
	message.SetBodyString(mail.TypeTextPlain, n.Body)

	err = emailClient.DialAndSend(message)
	if message.IsDelivered() {
		return db.NotificationStatusSent, err
	}

	var sendErr *mail.SendError
	if errors.As(err, &sendErr) && sendErr.Reason == mail.ErrSMTPRcptTo && !sendErr.IsTemp() {
		return db.NotificationStatusFailed, err
	}

	return db.NotificationStatusPending, err
}

// sendTelegram returns the status of n after a delivery attempt: sent if any
// bot of the user got it, pending if no bot did and an error was not caused by
// the bot.
func sendTelegram(n *db.Notification) (string, error) {
	bots, err := db.GetEnabledTelegramBotsByUserID(n.UserID)
	if err != nil {
		return db.NotificationStatusPending, err
	}

	if len(bots) == 0 {
		return db.NotificationStatusFailed, errors.New("no enabled telegram bot")
	}

	var (
		errs             []error
		delivered, retry bool
	)

	for i, bot := range bots {
		if i > 0 {
			time.Sleep(150 * time.Millisecond)
		}

		botRetry, err := sendTelegramMessage(&bot, n.Body)
		if err != nil {
			errs = append(errs, fmt.Errorf("bot %d: %w", bot.ID, err))
			retry = retry || botRetry

			continue
		}

		delivered = true
	}

	switch {
	case delivered:
		return db.NotificationStatusSent, errors.Join(errs...)
	case retry:
		return db.NotificationStatusPending, errors.Join(errs...)
	default:
		return db.NotificationStatusFailed, errors.Join(errs...)
	}
}

// sendTelegramMessage returns whether a failed send should be retried: the
// error was not caused by the bot.
func sendTelegramMessage(bot *db.TelegramBot, text string) (retry bool, err error) {
	endpoint := fmt.Sprintf("%s%s/sendMessage", telegramAPIURL, bot.Token)
	msg := telegramMessage{
		ChatID: bot.ChatID,
		Text:   text,
	}

	jsonMessage, err := json.Marshal(msg)
	if err != nil {
		return false, fmt.Errorf("error while marshaling telegram message: %w", err)
	}

	client := &http.Client{Timeout: 10 * time.Second}

	// A *url.Error contains the URL, and the URL contains the bot token.
	var urlErr *url.Error

	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewBuffer(jsonMessage))
	if err != nil {
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return false, fmt.Errorf("error while creating telegram message request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}

		return true, fmt.Errorf("error while sending telegram message: %w", err)
	}

	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("error while closing telegram response body: %w", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		var apiErr struct {
			Description string `json:"description"`
		}

		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&apiErr)

		retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError

		return retry, fmt.Errorf("telegram API returned status %s: %s", resp.Status, apiErr.Description)
	}

	logger.Debug("telegram message sent successfully", "to", bot.ChatID)

	return false, nil
}

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"samuelemusiani/sasso/server/db"
	"samuelemusiani/sasso/server/notify"
)

var (
	telegramBotTokenRegex  = regexp.MustCompile(`^\d{10}:(\w|-){35}$`)
	telegramBotChatIDRegex = regexp.MustCompile(`^-?\d{5,20}$`)
)

type returnedTelegramBot struct {
	ID      uint   `json:"id"`
	Name    string `json:"name"`
	Notes   string `json:"notes"`
	ChatID  string `json:"chat_id"`
	Enabled bool   `json:"enabled"`
}

func listTelegramBots(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	bots, err := db.GetTelegramBotsByUserID(userID)
	if err != nil {
		logger.Error("Failed to retrieve telegram bots", "error", err)
		http.Error(w, "Failed to retrieve telegram bots", http.StatusInternalServerError)

		return
	}

	returnedBots := make([]returnedTelegramBot, 0, len(bots))
	for _, bot := range bots {
		returnedBots = append(returnedBots, returnedTelegramBot{
			ID:      bot.ID,
			Name:    bot.Name,
			Notes:   bot.Notes,
			ChatID:  bot.ChatID,
			Enabled: bot.Enabled,
		})
	}

	if err := json.NewEncoder(w).Encode(returnedBots); err != nil {
		logger.Error("Failed to encode telegram bots", "error", err)
		http.Error(w, "Failed to encode telegram bots", http.StatusInternalServerError)

		return
	}
}

type createTelegramBotRequest struct {
	Name   string `json:"name"`
	Notes  string `json:"notes"`
	Token  string `json:"token"`
	ChatID string `json:"chat_id"`
}

func createTelegramBot(w http.ResponseWriter, r *http.Request) {
	userID := mustGetUserIDFromContext(r)

	var req createTelegramBotRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	if req.Name == "" || req.Token == "" || req.ChatID == "" {
		http.Error(w, "Name, token, and chat_id are required", http.StatusBadRequest)

		return
	}

	if !telegramBotTokenRegex.MatchString(req.Token) {
		http.Error(w, "Invalid Telegram bot token format", http.StatusBadRequest)

		return
	}

	if !telegramBotChatIDRegex.MatchString(req.ChatID) {
		http.Error(w, "Invalid Telegram chat ID format", http.StatusBadRequest)

		return
	}

	if utf8.RuneCountInString(req.Notes) > 256 {
		http.Error(w, "Notes must be at most 256 characters", http.StatusBadRequest)

		return
	}

	err := db.CreateTelegramBot(req.Name, req.Notes, req.Token, req.ChatID, userID, limitsConfig.MaxTelegramBotsPerUser)
	if errors.Is(err, db.ErrInsufficientResources) {
		http.Error(w, "Maximum number of Telegram bots reached", http.StatusConflict)

		return
	}

	if err != nil {
		logger.Error("Failed to create telegram bot", "userID", userID, "error", err)
		http.Error(w, "Failed to create telegram bot", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusCreated)
}

func deleteTelegramBot(w http.ResponseWriter, r *http.Request) {
	sbotID := chi.URLParam(r, "id")

	botID, err := strconv.ParseUint(sbotID, 10, 32)
	if err != nil {
		http.Error(w, "Invalid bot ID", http.StatusBadRequest)

		return
	}

	userID := mustGetUserIDFromContext(r)

	err = db.DeleteTelegramBot(uint(botID), userID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "Telegram bot not found", http.StatusNotFound)
		} else {
			logger.Error("Failed to delete telegram bot", "botID", botID, "userID", userID, "error", err)
			http.Error(w, "Failed to delete telegram bot", http.StatusInternalServerError)
		}

		return
	}
}

func testTelegramBot(w http.ResponseWriter, r *http.Request) {
	sbotID := chi.URLParam(r, "id")

	botID, err := strconv.ParseUint(sbotID, 10, 32)
	if err != nil {
		http.Error(w, "Invalid bot ID", http.StatusBadRequest)

		return
	}

	userID := mustGetUserIDFromContext(r)

	bot, err := db.GetTelegramBotByID(uint(botID))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "Telegram bot not found", http.StatusNotFound)
		} else {
			logger.Error("Failed to retrieve telegram bot", "botID", botID, "userID", userID, "error", err)
			http.Error(w, "Failed to retrieve telegram bot", http.StatusInternalServerError)
		}

		return
	}

	if bot.UserID != userID {
		http.Error(w, "Telegram bot not found", http.StatusNotFound)

		return
	}

	if !telegramTests.allow(userID) {
		http.Error(w, "At most one test notification per minute", http.StatusTooManyRequests)

		return
	}

	err = notify.SendTestBotNotification(bot, "Test notification from Sasso")
	if err != nil {
		logger.Error("Failed to send test notification", "botID", botID, "userID", userID, "error", err)
		http.Error(w, "Failed to send test notification", http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// telegramTestLimiter allows one test notification per user per minute
type telegramTestLimiter struct {
	mu   sync.Mutex
	last map[uint]time.Time
}

var telegramTests = telegramTestLimiter{mu: sync.Mutex{}, last: map[uint]time.Time{}}

func (l *telegramTestLimiter) allow(userID uint) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()

	for id, t := range l.last {
		if now.Sub(t) >= time.Minute {
			delete(l.last, id)
		}
	}

	if _, ok := l.last[userID]; ok {
		return false
	}

	l.last[userID] = now

	return true
}

type toggleTelegramBotRequest struct {
	Enabled bool `json:"enabled"`
}

func enableDisableTelegramBot(w http.ResponseWriter, r *http.Request) {
	sbotID := chi.URLParam(r, "id")

	botID, err := strconv.ParseUint(sbotID, 10, 32)
	if err != nil {
		http.Error(w, "Invalid bot ID", http.StatusBadRequest)

		return
	}

	var req toggleTelegramBotRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)

		return
	}

	userID := mustGetUserIDFromContext(r)

	err = db.ChangeTelegramBotEnabled(uint(botID), userID, req.Enabled)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.Error(w, "Telegram bot not found", http.StatusNotFound)
		} else {
			logger.Error("Failed to change telegram bot enabled status", "botID", botID, "userID", userID, "error", err)
			http.Error(w, "Failed to change telegram bot enabled status", http.StatusInternalServerError)
		}

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

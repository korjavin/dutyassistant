package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/korjavin/dutyassistant/internal/store"
	"github.com/korjavin/dutyassistant/internal/store/sqlite"
	"github.com/korjavin/dutyassistant/internal/telegram/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	gradeAdmin   int64 = 123
	gradeGroup   int64 = -100123
	gradeMessage       = 42
)

func TestDelayedReportGrade(t *testing.T) {
	tests := []struct {
		name       string
		rejectEdit bool
		failSave   bool
		monthEnd   bool
		wantEdit   string
		wantDM     string
		wantSaved  bool
		withEar    bool
	}{
		{
			name: "next Berlin day", wantEdit: "Masha gets 5 for 2026-10-24", wantSaved: true,
		},
		{
			name: "edit rejected after save", rejectEdit: true, wantSaved: true, withEar: true,
			wantEdit: "Masha gets 5👂 for 2026-10-24", wantDM: "Saved 5👂 for Masha on 2026-10-24.",
		},
		{
			name: "edit rejected after failed save", rejectEdit: true, failSave: true,
			wantEdit: "Failed to save the score", wantDM: "Could not save the score for Masha on 2026-10-24.",
		},
		{
			name: "month end", monthEnd: true, wantEdit: "the results for October 2026 are already published",
		},
		{
			name: "month end edit rejected", monthEnd: true, rejectEdit: true,
			wantEdit: "the results for October 2026 are already published",
			wantDM:   "Scoring is closed for October 2026. The score was not saved.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newDelayedGradeTest(t, tt.monthEnd)
			if tt.failSave {
				env.bot.handlers.Store = failingGradeSave{env.store}
			}
			env.rejectEdit = tt.rejectEdit
			button := env.button
			marked := "✓5"
			if tt.withEar {
				button = env.earButton
				marked = "✓5👂"
			}
			env.tap(gradeAdmin, button)

			edits := env.requests["editMessageText"]
			require.Len(t, edits, 1)
			assert.Equal(t, strconv.Itoa(gradeMessage), edits[0].Get("message_id"))
			assert.Contains(t, edits[0].Get("text"), tt.wantEdit)
			assert.Contains(t, edits[0].Get("text"), env.issued.Format(time.DateOnly))
			dms := env.messagesTo(gradeAdmin)
			if tt.wantDM != "" {
				require.Equal(t, []string{tt.wantDM}, dms)
			} else {
				assert.Empty(t, dms)
			}

			// Checking the entire month catches a score attached to the wrong date or user.
			ratings, err := env.store.GetCurrentMonthParticipantRatings(t.Context(), env.issued)
			require.NoError(t, err)
			if !tt.wantSaved {
				assert.Empty(t, ratings)
				assert.Empty(t, env.messagesTo(gradeGroup))
				return
			}
			require.Len(t, ratings, 1)
			assert.Equal(t, env.participant.ID, ratings[0].ParticipantID)
			assert.Equal(t, env.issued.Format(time.DateOnly), ratings[0].RatingDate.Format(time.DateOnly))
			assert.Equal(t, 5, ratings[0].Score)
			assert.Equal(t, tt.withEar, ratings[0].HasEar)
			assert.Contains(t, edits[0].Get("reply_markup"), `"text":"`+marked+`"`)
			require.Len(t, env.messagesTo(gradeGroup), 1)
			assert.Contains(t, env.messagesTo(gradeGroup)[0], "Daily Ratings for 2026-10-24")

			env.tap(gradeAdmin, button)
			assert.Len(t, env.requests["answerCallbackQuery"], 2)
			assert.Len(t, env.messagesTo(gradeGroup), 1, "retry must not repost the summary")
		})
	}
}

func TestReportGradeCallbackValidation(t *testing.T) {
	env := newDelayedGradeTest(t, false)
	id := strings.Split(env.button, ":")[1]
	env.tap(gradeAdmin, "rep_set:9223372036854775807:4")
	require.Equal(t, []string{"This report is unavailable. The score was not saved."}, env.messagesTo(gradeAdmin))

	for _, data := range []string{
		"rep_set:9223372036854775807:6",
		"rep_set:0:4",
		"rep_set:-1:4",
		"rep_set:+" + id + ":4",
		"rep_set:0" + id + ":4",
		"rep_set:" + id + ":04",
		"rep_set:" + id + ":+4",
		"rep_set:" + id + ":4e",
		"rep_set:" + id + ":4:extra",
		"rep_set:" + id,
	} {
		env.tap(gradeAdmin, data)
	}
	env.tap(env.participant.TelegramUserID, env.button)
	env.tap(env.participant.TelegramUserID, "rep_set:9223372036854775807:4")
	assert.Len(t, env.requests["sendMessage"], 1, "only the admin receives the unavailable notice")
	assert.Empty(t, env.requests["editMessageText"])
	ratings, err := env.store.GetCurrentMonthParticipantRatings(t.Context(), env.issued)
	require.NoError(t, err)
	assert.Empty(t, ratings)
}

type delayedGradeTest struct {
	bot         *Bot
	store       store.Store
	participant *store.User
	issued      time.Time
	button      string
	earButton   string
	requests    map[string][]url.Values
	rejectEdit  bool
}

func newDelayedGradeTest(t *testing.T, monthEnd bool) *delayedGradeTest {
	t.Helper()
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	windowDay := 24
	if monthEnd {
		windowDay = 31
	}
	issued := time.Date(2026, time.October, windowDay, 20, 45, 0, 0, berlin)
	now := time.Date(2026, time.October, 25, 0, 15, 0, 0, berlin)
	if monthEnd {
		now = time.Date(2026, time.October, 31, 21, 0, 0, 0, berlin)
	}
	originalNow := handlers.TimeNow
	clock := issued
	handlers.TimeNow = func() time.Time { return clock }
	t.Cleanup(func() { handlers.TimeNow = originalNow })

	dbPath := filepath.Join(t.TempDir(), "grades.db")
	st, err := sqlite.New(t.Context(), dbPath)
	require.NoError(t, err)
	participant := &store.User{TelegramUserID: 456, FirstName: "Masha", IsActive: true}
	require.NoError(t, st.CreateUser(t.Context(), participant))
	env := &delayedGradeTest{participant: participant, issued: issued, requests: make(map[string][]url.Values)}
	api, err := tgbotapi.NewBotAPIWithClient("TOKEN", tgbotapi.APIEndpoint, &http.Client{Transport: commandsRoundTripFunc(env.telegramResponse)})
	require.NoError(t, err)

	h := handlers.NewWithAdminID(st, nil, gradeGroup, gradeAdmin, nil)
	h.Bot = api
	finalized, err := h.FinalizeDailyReports(t.Context(), issued)
	require.NoError(t, err)
	require.Equal(t, 1, finalized)
	messages := env.requests["sendMessage"]
	require.Len(t, messages, 2)
	require.Equal(t, strconv.FormatInt(gradeAdmin, 10), messages[1].Get("chat_id"))
	var keyboard tgbotapi.InlineKeyboardMarkup
	require.NoError(t, json.Unmarshal([]byte(messages[1].Get("reply_markup")), &keyboard))
	rows := keyboard.InlineKeyboard
	require.NotEmpty(t, rows)
	scores := rows[len(rows)-1]
	require.Len(t, scores, 6)
	require.NotNil(t, scores[4].CallbackData)
	require.NotNil(t, scores[5].CallbackData)
	env.button = *scores[4].CallbackData
	env.earButton = *scores[5].CallbackData
	clear(env.requests)

	// Reopen persistent data and use a new handler, as after a restart.
	env.store, err = sqlite.New(t.Context(), dbPath)
	require.NoError(t, err)
	clock = now
	fresh := handlers.NewWithAdminID(env.store, nil, gradeGroup, gradeAdmin, nil)
	fresh.Bot = api
	env.bot = &Bot{api: api, handlers: fresh, groupID: gradeGroup, ownerID: gradeAdmin}
	return env
}

// telegramResponse follows the Telegram Bot API response envelope and result
// types for sending messages, editing them, and acknowledging callbacks.
// https://core.telegram.org/bots/api#making-requests
// https://core.telegram.org/bots/api#sendmessage
// https://core.telegram.org/bots/api#editmessagetext
// https://core.telegram.org/bots/api#answercallbackquery
func (e *delayedGradeTest) telegramResponse(req *http.Request) *http.Response {
	method := path.Base(req.URL.Path)
	_ = req.ParseForm()
	e.requests[method] = append(e.requests[method], req.Form)
	status := http.StatusOK
	body := `{"ok":true,"result":{"message_id":42,"chat":{"id":123,"type":"private"}}}`
	switch method {
	case "getMe":
		body = `{"ok":true,"result":{"id":999,"is_bot":true,"first_name":"Bot","username":"dish_bot"}}`
	case "getChatMember":
		body = `{"ok":true,"result":{"status":"member","user":{"id":456,"is_bot":false,"first_name":"Masha"}}}`
	case "answerCallbackQuery":
		body = `{"ok":true,"result":true}`
	case "editMessageText":
		if e.rejectEdit {
			status = http.StatusBadRequest
			body = `{"ok":false,"error_code":400,"description":"Bad Request: message can't be edited"}`
		}
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func (e *delayedGradeTest) tap(from int64, data string) {
	e.bot.handleUpdate(tgbotapi.Update{CallbackQuery: &tgbotapi.CallbackQuery{
		ID:   strconv.Itoa(len(e.requests["answerCallbackQuery"]) + 1),
		From: &tgbotapi.User{ID: from},
		Message: &tgbotapi.Message{
			MessageID: gradeMessage,
			Date:      int(e.issued.Unix()),
			Chat:      &tgbotapi.Chat{ID: gradeAdmin, Type: "private"},
		},
		Data: data,
	}})
}

func (e *delayedGradeTest) messagesTo(chatID int64) []string {
	var messages []string
	for _, form := range e.requests["sendMessage"] {
		if form.Get("chat_id") == strconv.FormatInt(chatID, 10) {
			messages = append(messages, form.Get("text"))
		}
	}
	return messages
}

type failingGradeSave struct {
	store.Store
}

func (failingGradeSave) SaveParticipantRating(context.Context, *store.ParticipantDailyRating) error {
	return errors.New("test rating write failure")
}

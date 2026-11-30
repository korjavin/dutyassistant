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
			name: "month end", monthEnd: true, wantEdit: "Scoring is closed for December 2026.",
		},
		{
			name: "month end edit rejected", monthEnd: true, rejectEdit: true,
			wantEdit: "Scoring is closed for December 2026.",
			wantDM:   "Scoring is closed for December 2026. The score was not saved.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newDelayedGradeTest(t, tt.monthEnd)
			if tt.monthEnd {
				env.now = time.Date(2027, time.January, 1, 20, 45, 0, 0, env.issued.Location())
			}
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

func TestMonthEndGradeAndWinnersAnnouncement(t *testing.T) {
	env := newDelayedGradeTest(t, true)
	berlin := env.issued.Location()
	first := func(hour, minute int) time.Time {
		return time.Date(2027, time.January, 1, hour, minute, 0, 0, berlin)
	}
	send := env.bot.handlers.SendMonthlyRatingsWinnersAnnouncement
	sent, err := send(time.Date(2026, time.December, 31, 21, 0, 0, 0, berlin))
	require.NoError(t, err)
	require.False(t, sent)
	require.Empty(t, env.messagesTo(gradeGroup))

	env.tap(gradeAdmin, env.approveButton) // Confirm the proposal after midnight.
	require.Len(t, env.messagesTo(gradeGroup), 1)
	assert.Contains(t, env.messagesTo(gradeGroup)[0], "Daily Ratings for 2026-12-31")
	assert.Contains(t, env.messagesTo(gradeGroup)[0], "Masha: 3")

	// An early January report can already have a grade by the participant reminder.
	require.NoError(t, env.store.SaveParticipantRating(t.Context(), &store.ParticipantDailyRating{
		ParticipantID: env.participant.ID, RatingDate: first(18, 30), Score: 4,
	}))
	env.now = first(18, 45)
	requested, err := env.bot.handlers.SendDailyReportRequests(t.Context(), env.now)
	require.NoError(t, err)
	require.Equal(t, 1, requested)
	env.now = first(20, 44)
	env.tap(gradeAdmin, env.earButton) // Change the score just before finalization.
	require.Len(t, env.messagesTo(gradeGroup), 2)
	assert.Contains(t, env.messagesTo(gradeGroup)[1], "Monthly Standings (December 2026)")
	assert.Contains(t, env.messagesTo(gradeGroup)[1], "Masha: 5e")

	env.now = first(20, 45)
	env.tap(gradeAdmin, env.button) // The edit removes the score buttons at the cutoff.
	_, reportID, _ := strings.Cut(env.approveButton, ":")
	env.tap(gradeAdmin, "rep_no:"+reportID) // A legacy button cannot restore the score buttons.
	edits := env.requests["editMessageText"]
	require.Len(t, edits, 4)
	for _, edit := range edits[2:] {
		assert.Contains(t, edit.Get("text"), "Scoring is closed for December 2026.")
		assert.Empty(t, edit.Get("reply_markup"))
	}
	sent, err = send(env.now)
	require.NoError(t, err)
	require.False(t, sent)
	require.Len(t, env.messagesTo(gradeGroup), 2)

	sent, err = send(first(21, 0))
	require.NoError(t, err)
	require.True(t, sent)
	groupMessages := env.messagesTo(gradeGroup)
	require.Len(t, groupMessages, 3)
	assert.Contains(t, groupMessages[2], "Monthly participant ratings for December 2026")
	assert.Contains(t, groupMessages[2], "1st: Masha with 5 point(s), 1 ear(s)")
	assert.Contains(t, groupMessages[2], "5 point(s), 1 ear(s) across 1 rated day(s)")
	assert.NotContains(t, groupMessages[2], "January 2027")

	winner, granted, err := env.store.GetSviniyaMonthlyGrant(t.Context(), 2026, time.December)
	require.NoError(t, err)
	assert.True(t, granted)
	assert.Equal(t, env.participant.ID, winner)
	_, granted, err = env.store.GetSviniyaMonthlyGrant(t.Context(), 2027, time.January)
	require.NoError(t, err)
	assert.False(t, granted)
}

func TestMonthEndGradingAndAnnouncementSkipPreviouslyAwardedMonth(t *testing.T) {
	env := newDelayedGradeTest(t, true)
	ctx := t.Context()
	berlin := env.issued.Location()
	previousWinner := &store.User{TelegramUserID: 789, FirstName: "Petya", IsActive: true}
	require.NoError(t, env.store.CreateUser(ctx, previousWinner))
	require.NoError(t, env.store.SaveParticipantRating(ctx, &store.ParticipantDailyRating{
		ParticipantID: previousWinner.ID, RatingDate: env.issued, Score: 4,
	}))
	require.NoError(t, env.store.SaveParticipantRating(ctx, &store.ParticipantDailyRating{
		ParticipantID: env.participant.ID, RatingDate: env.issued, Score: 3,
	}))
	// The old last-day 21:00 job granted Petya the award before the rollout.
	require.NoError(t, env.store.GrantSviniyaForMonth(ctx, 2026, time.December, previousWinner.ID))

	env.now = time.Date(2026, time.December, 31, 21, 0, 0, 0, berlin)
	env.tap(gradeAdmin, env.earButton) // A score of five would change the winner.
	env.now = time.Date(2027, time.January, 1, 20, 44, 0, 0, berlin)
	env.tap(gradeAdmin, env.approveButton)
	edits := env.requests["editMessageText"]
	require.Len(t, edits, 2)
	for _, edit := range edits {
		assert.Contains(t, edit.Get("text"), "Scoring is closed for December 2026.")
		assert.Empty(t, edit.Get("reply_markup"))
	}

	sent, err := env.bot.handlers.SendMonthlyRatingsWinnersAnnouncement(time.Date(2027, time.January, 1, 21, 0, 0, 0, berlin))
	require.NoError(t, err)
	assert.False(t, sent)
	assert.Empty(t, env.messagesTo(gradeGroup))
	totals, err := env.store.GetMonthlyParticipantTotals(ctx, 2026, time.December)
	require.NoError(t, err)
	require.Len(t, totals, 2)
	assert.Equal(t, previousWinner.ID, totals[0].ParticipantID)
	assert.Equal(t, 3, totals[1].TotalScore)
	assert.Zero(t, totals[1].EarCount)
	balance, err := env.store.GetSviniyaBalance(ctx, previousWinner.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, balance.Balance)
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
	bot           *Bot
	store         store.Store
	participant   *store.User
	issued        time.Time
	now           time.Time
	approveButton string
	button        string
	earButton     string
	requests      map[string][]url.Values
	rejectEdit    bool
}

func newDelayedGradeTest(t *testing.T, monthEnd bool) *delayedGradeTest {
	t.Helper()
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	issued := time.Date(2026, time.October, 24, 20, 45, 0, 0, berlin)
	if monthEnd {
		issued = time.Date(2026, time.December, 31, 20, 45, 0, 0, berlin)
	}
	env := &delayedGradeTest{issued: issued, now: issued, requests: make(map[string][]url.Values)}
	originalNow := handlers.TimeNow
	handlers.TimeNow = func() time.Time { return env.now }
	t.Cleanup(func() { handlers.TimeNow = originalNow })

	dbPath := filepath.Join(t.TempDir(), "grades.db")
	st, err := sqlite.New(t.Context(), dbPath)
	require.NoError(t, err)
	participant := &store.User{TelegramUserID: 456, FirstName: "Masha", IsActive: true}
	require.NoError(t, st.CreateUser(t.Context(), participant))
	env.participant = participant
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
	require.Len(t, rows, 2)
	require.NotEmpty(t, rows[0])
	require.NotNil(t, rows[0][0].CallbackData)
	env.approveButton = *rows[0][0].CallbackData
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
	env.now = time.Date(issued.Year(), issued.Month(), issued.Day()+1, 0, 15, 0, 0, berlin)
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

package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCronSundayScheduleBerlin(t *testing.T) {
	// Registration happens without calling job dependencies or reading chore history.
	c, err := newCron(nil, nil, nil, nil, nil, 1, -100123)
	require.NoError(t, err)
	loc := c.Location()
	require.Equal(t, "Europe/Berlin", loc.String())

	entries := c.Entries()
	sundays := []time.Time{
		time.Date(2026, time.July, 26, 0, 0, 0, 0, loc),
		time.Date(2026, time.November, 29, 0, 0, 0, 0, loc),
	}
	for _, sunday := range sundays {
		t.Run(sunday.Format(time.DateOnly), func(t *testing.T) {
			nextDay := sunday.AddDate(0, 0, 1)
			nextRuns := make([]string, 0, len(entries))
			for _, entry := range entries {
				next := entry.Schedule.Next(sunday.Add(-time.Second))
				localTime := next.In(loc).Format(time.TimeOnly)
				nextRuns = append(nextRuns, localTime)
				assert.True(t, next.Before(nextDay), "expected a run on Sunday, got %v", next)
				if localTime != "00:00:00" { // The recurring chores job runs every minute.
					assert.False(t, entry.Schedule.Next(next).Before(nextDay), "extra run after %v", next)
				}
			}

			// Sundays have the regular jobs, with no weekly chore leaderboard.
			assert.ElementsMatch(t, []string{
				"00:00:00", // Recurring and scheduled chores
				"07:30:00", // Duty assignment
				"18:45:00", // Daily report requests
				"20:45:00", // Daily report finalization
				"21:00:00", // Duty completion
				"21:00:00", // Month-end participant ratings check
			}, nextRuns)
		})
	}
}

func TestCreateHTTPServer(t *testing.T) {
	handler := http.NewServeMux()
	srv := createHTTPServer(handler)

	assert.NotNil(t, srv)
	assert.Equal(t, ":8080", srv.Addr)
	assert.Equal(t, handler, srv.Handler)
	assert.Equal(t, 10*time.Second, srv.ReadHeaderTimeout)
	assert.Equal(t, 30*time.Second, srv.ReadTimeout)
	assert.Equal(t, 30*time.Second, srv.WriteTimeout)
	assert.Equal(t, 60*time.Second, srv.IdleTimeout)
	assert.Equal(t, 1<<20, srv.MaxHeaderBytes)
}

func TestResolveLLMProvider(t *testing.T) {
	tests := []struct {
		name         string
		explicit     string
		anthropicKey string
		want         string
	}{
		{"default is openai", "", "", "openai"},
		{"anthropic key auto-selects anthropic", "", "sk-ant", "anthropic"},
		{"explicit openai wins over anthropic key", "openai", "sk-ant", "openai"},
		{"explicit anthropic", " Anthropic ", "", "anthropic"},
		{"unknown value falls back to auto", "gemini", "sk-ant", "anthropic"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveLLMProvider(tt.explicit, tt.anthropicKey); got != tt.want {
				t.Errorf("resolveLLMProvider(%q, %q) = %q, want %q", tt.explicit, tt.anthropicKey, got, tt.want)
			}
		})
	}
}

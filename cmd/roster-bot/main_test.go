package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCronScheduleOmitsSundayChoreLeaderboard(t *testing.T) {
	// Registration happens without calling job dependencies or reading chore history.
	c, err := newCron(nil, nil, nil, nil, nil, 1, -100123)
	require.NoError(t, err)
	loc := c.Location()
	require.Equal(t, "Europe/Berlin", loc.String())

	sunday := time.Date(2026, time.November, 29, 0, 0, 0, 0, loc)
	entries := c.Entries()
	nextRuns := make([]time.Time, 0, len(entries))
	for _, entry := range entries {
		nextRuns = append(nextRuns, entry.Schedule.Next(sunday))
	}

	assert.ElementsMatch(t, []time.Time{
		sunday.Add(time.Minute),                   // Recurring and scheduled chores
		sunday.Add(7*time.Hour + 30*time.Minute),  // Duty assignment
		sunday.Add(20 * time.Hour),                // Daily report requests
		sunday.Add(20*time.Hour + 45*time.Minute), // Daily report finalization
		sunday.Add(21 * time.Hour),                // Duty completion
		sunday.Add(21 * time.Hour),                // Month-end participant ratings check
	}, nextRuns)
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

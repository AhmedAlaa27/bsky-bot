package main

import (
	"strings"
	"testing"
)

func validEnv() map[string]string {
	return map[string]string{
		"TELEGRAM_TOKEN":    "123:abc",
		"TELEGRAM_OWNER_ID": "1001",
		"GEMINI_API_KEY":    "key",
		"BSKY_HANDLE":       "bot.bsky.social",
		"BSKY_APP_PASSWORD": "xxxx-xxxx-xxxx-xxxx",
		"DB_PATH":           "bot.db",
	}
}

func TestLoadConfig(t *testing.T) {
	cfg, err := loadConfig(func(k string) string { return validEnv()[k] })
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	want := config{
		telegramToken: "123:abc",
		ownerID:       1001,
		bskyHandle:    "bot.bsky.social",
		bskyPassword:  "xxxx-xxxx-xxxx-xxxx",
		dbPath:        "bot.db",
	}
	if cfg != want {
		t.Errorf("config = %+v, want %+v", cfg, want)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	tests := []struct {
		name    string
		change  map[string]string
		wantMsg []string
	}{
		{"missing token", map[string]string{"TELEGRAM_TOKEN": ""}, []string{"TELEGRAM_TOKEN"}},
		{"missing gemini key", map[string]string{"GEMINI_API_KEY": ""}, []string{"GEMINI_API_KEY"}},
		{"missing several", map[string]string{"BSKY_HANDLE": "", "DB_PATH": ""}, []string{"BSKY_HANDLE", "DB_PATH"}},
		{"owner not a number", map[string]string{"TELEGRAM_OWNER_ID": "@me"}, []string{"TELEGRAM_OWNER_ID"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			for k, v := range tt.change {
				env[k] = v
			}
			_, err := loadConfig(func(k string) string { return env[k] })
			if err == nil {
				t.Fatal("want error, got nil")
			}
			for _, m := range tt.wantMsg {
				if !strings.Contains(err.Error(), m) {
					t.Errorf("error %q does not mention %s", err, m)
				}
			}
			if strings.Contains(err.Error(), "xxxx-xxxx") {
				t.Errorf("error leaks the app password: %q", err)
			}
		})
	}
}

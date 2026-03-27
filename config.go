package main

import (
	"encoding/json"
	"os"
	"time"
)

type Config struct {
	Port        string         `json:"port"`
	GracePeriod time.Duration  `json:"grace_period_seconds"`
	ProTime     *ProTimeConfig `json:"protime,omitempty"`
	Ntfy        *NtfyConfig    `json:"ntfy,omitempty"`
}

type NtfyConfig struct {
	URL               string `json:"url"`                          // e.g. "https://ntfy.sh"
	CommandTopic      string `json:"command_topic"`                 // topic to listen for incoming commands
	NotificationTopic string `json:"notification_topic,omitempty"` // topic for outgoing notifications; defaults to command_topic
	Username          string `json:"username,omitempty"`
	Password          string `json:"password,omitempty"`
}

type ProTimeConfig struct {
	Enabled      bool   `json:"enabled"`
	URL          string `json:"url"`
	Username     string `json:"username,omitempty"`    // Can be set in config or PROTIME_USERNAME env var
	Password     string `json:"password,omitempty"`    // Can be set in config or PROTIME_PASSWORD env var
	TOTPSecret   string `json:"totp_secret,omitempty"` // Base32 TOTP secret for 2FA; can be set via PROTIME_TOTP_SECRET env var
	EarliestHour string `json:"earliest_hour,omitempty"` // e.g. "06:30", default "06:30"
	LatestHour   string `json:"latest_hour,omitempty"`   // e.g. "21:30", default "21:30"
	WeekdaysOnly bool   `json:"weekdays_only"`           // default true
}

func LoadConfig(path string) (*Config, error) {
	// Default config
	cfg := &Config{
		Port:        "8080",
		GracePeriod: 2 * time.Minute,
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil // Return defaults if no config file
		}
		return nil, err
	}

	// Temporary struct to handle seconds as integer
	var raw struct {
		Port               string          `json:"port"`
		GracePeriodSeconds int             `json:"grace_period_seconds"`
		ProTime            *ProTimeConfig  `json:"protime,omitempty"`
		Ntfy               *NtfyConfig     `json:"ntfy,omitempty"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	if raw.Port != "" {
		cfg.Port = raw.Port
	}
	if raw.GracePeriodSeconds > 0 {
		cfg.GracePeriod = time.Duration(raw.GracePeriodSeconds) * time.Second
	}
	cfg.ProTime = raw.ProTime
	cfg.Ntfy = raw.Ntfy

	// Set defaults and environment variable overrides for ProTime
	if cfg.ProTime != nil && cfg.ProTime.Enabled {
		// Defaults for work hours
		if cfg.ProTime.EarliestHour == "" {
			cfg.ProTime.EarliestHour = "06:30"
		}
		if cfg.ProTime.LatestHour == "" {
			cfg.ProTime.LatestHour = "21:30"
		}
		// WeekdaysOnly defaults to true if not explicitly set in JSON
		// Since bool defaults to false, we check if it was in the raw JSON
		// For simplicity, we'll default to true in the protime.go logic

		// Environment variables override config file credentials
		if envUser := os.Getenv("PROTIME_USERNAME"); envUser != "" {
			cfg.ProTime.Username = envUser
		}
		if envPass := os.Getenv("PROTIME_PASSWORD"); envPass != "" {
			cfg.ProTime.Password = envPass
		}
		if envTOTP := os.Getenv("PROTIME_TOTP_SECRET"); envTOTP != "" {
			cfg.ProTime.TOTPSecret = envTOTP
		}
	}

	return cfg, nil
}

func (c *Config) Save(path string) error {
	raw := struct {
		Port               string         `json:"port"`
		GracePeriodSeconds int            `json:"grace_period_seconds"`
		ProTime            *ProTimeConfig `json:"protime,omitempty"`
		Ntfy               *NtfyConfig    `json:"ntfy,omitempty"`
	}{
		Port:               c.Port,
		GracePeriodSeconds: int(c.GracePeriod.Seconds()),
		ProTime:            c.ProTime,
		Ntfy:               c.Ntfy,
	}

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0600)
}

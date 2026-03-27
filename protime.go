package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

type ClockAction string

const (
	ClockIn  ClockAction = "in"
	ClockOut ClockAction = "out"
)

type ProTimeClient struct {
	URL          string
	Username     string
	Password     string
	Timeout      time.Duration
	Headless     bool
	EarliestHour string // "HH:MM" format
	LatestHour   string // "HH:MM" format
	WeekdaysOnly bool
}

func NewProTimeClient(url, username, password, earliestHour, latestHour string, weekdaysOnly bool) *ProTimeClient {
	// Check for debug mode via environment variable
	headless := os.Getenv("PROTIME_DEBUG") == ""

	return &ProTimeClient{
		URL:          url,
		Username:     username,
		Password:     password,
		Timeout:      30 * time.Second,
		Headless:     headless,
		EarliestHour: earliestHour,
		LatestHour:   latestHour,
		WeekdaysOnly: weekdaysOnly,
	}
}

// isWithinWorkHours checks if the current time is within configured work hours
func (p *ProTimeClient) isWithinWorkHours() (bool, string) {
	now := time.Now()

	// Check weekday
	if p.WeekdaysOnly {
		weekday := now.Weekday()
		if weekday == time.Saturday || weekday == time.Sunday {
			return false, fmt.Sprintf("today is %s (weekends disabled)", weekday)
		}
	}

	// Parse earliest hour
	earliest, err := time.Parse("15:04", p.EarliestHour)
	if err != nil {
		log.Printf("ProTime: Warning - invalid earliest_hour format %q, using 06:30", p.EarliestHour)
		earliest, _ = time.Parse("15:04", "06:30")
	}

	// Parse latest hour
	latest, err := time.Parse("15:04", p.LatestHour)
	if err != nil {
		log.Printf("ProTime: Warning - invalid latest_hour format %q, using 21:30", p.LatestHour)
		latest, _ = time.Parse("15:04", "21:30")
	}

	// Get current time as HH:MM for comparison
	currentTime, _ := time.Parse("15:04", now.Format("15:04"))

	if currentTime.Before(earliest) {
		return false, fmt.Sprintf("current time %s is before earliest hour %s", now.Format("15:04"), p.EarliestHour)
	}

	if currentTime.After(latest) {
		return false, fmt.Sprintf("current time %s is after latest hour %s", now.Format("15:04"), p.LatestHour)
	}

	return true, ""
}

// Clock performs a clock in or out action on ProTime
// action: ClockIn or ClockOut
// Returns nil if successful or if already in desired state
func (p *ProTimeClient) Clock(action ClockAction) error {
	log.Printf("ProTime: Starting clock %s for %s (headless=%v)", action, p.URL, p.Headless)

	// Check if within work hours
	if withinHours, reason := p.isWithinWorkHours(); !withinHours {
		log.Printf("ProTime: Skipping clock %s - %s", action, reason)
		return nil
	}

	// Launch browser (Rod will auto-download if needed)
	// Leakless(false) avoids Windows Defender false positive on leakless.exe
	l := launcher.New().Headless(p.Headless).Leakless(false)
	defer l.Cleanup()

	controlURL, err := l.Launch()
	if err != nil {
		return fmt.Errorf("failed to launch browser: %w", err)
	}

	browser := rod.New().ControlURL(controlURL)
	if err := browser.Connect(); err != nil {
		return fmt.Errorf("failed to connect to browser: %w", err)
	}
	defer browser.MustClose()

	page, err := browser.Page(proto.TargetCreateTarget{URL: p.URL})
	if err != nil {
		return fmt.Errorf("failed to open page: %w", err)
	}

	if err := page.WaitStable(time.Second); err != nil {
		return fmt.Errorf("page not stable: %w", err)
	}

	// Login
	log.Printf("ProTime: Logging in as %s", p.Username)

	usernameField, err := page.Timeout(p.Timeout).Element(`input[name="username"]`)
	if err != nil {
		return fmt.Errorf("failed to find username field: %w", err)
	}
	if err := usernameField.Input(p.Username); err != nil {
		return fmt.Errorf("failed to enter username: %w", err)
	}

	passwordField, err := page.Element(`input[name="password"]`)
	if err != nil {
		return fmt.Errorf("failed to find password field: %w", err)
	}
	if err := passwordField.Input(p.Password); err != nil {
		return fmt.Errorf("failed to enter password: %w", err)
	}

	submitBtn, err := page.Element(`button[name="commit"]`)
	if err != nil {
		return fmt.Errorf("failed to find submit button: %w", err)
	}
	if err := submitBtn.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("failed to click submit: %w", err)
	}

	log.Printf("ProTime: Waiting for page after login...")

	// Wait for page to load after login
	if err := page.WaitStable(2 * time.Second); err != nil {
		return fmt.Errorf("page not stable after login: %w", err)
	}

	// Find the clock button and check current status
	log.Printf("ProTime: Looking for clock button...")
	clockBtn, err := page.Timeout(p.Timeout).Element(`[data-testid="clockingWidget_clockInOutBtn"]`)
	if err != nil {
		return fmt.Errorf("failed to find clock button: %w", err)
	}

	// Get button text to determine current clock status
	buttonText, err := clockBtn.Text()
	if err != nil {
		return fmt.Errorf("failed to read clock button text: %w", err)
	}
	buttonText = strings.ToUpper(strings.TrimSpace(buttonText))
	log.Printf("ProTime: Clock button text: %q", buttonText)

	// Determine current status from button text
	// "CLOCK OUT" means currently clocked IN
	// "CLOCK IN" means currently clocked OUT
	currentlyClockedIn := strings.Contains(buttonText, "CLOCK OUT")

	// Check if we need to take action
	if action == ClockIn && currentlyClockedIn {
		log.Printf("ProTime: Already clocked in, skipping clock in action")
		go sendAlreadyNotification(action)
		return nil
	}
	if action == ClockOut && !currentlyClockedIn {
		log.Printf("ProTime: Already clocked out, skipping clock out action")
		go sendAlreadyNotification(action)
		return nil
	}

	// Proceed with clocking
	log.Printf("ProTime: Clicking clock button to clock %s", action)
	if err := clockBtn.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("failed to click clock button: %w", err)
	}

	// Click confirmation (no reason)
	log.Printf("ProTime: Looking for confirm button...")
	confirmBtn, err := page.Timeout(p.Timeout).Element(`[data-testid="clockingWidget_clockNoReason"]`)
	if err != nil {
		return fmt.Errorf("failed to find confirm button: %w", err)
	}

	log.Printf("ProTime: Confirming clock %s action", action)
	if err := confirmBtn.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("failed to click confirm button: %w", err)
	}

	// Wait a moment for the action to complete
	if err := page.WaitStable(2 * time.Second); err != nil {
		log.Printf("ProTime: Warning - page not stable after confirm: %v", err)
	}

	log.Printf("ProTime: Clock %s completed successfully", action)

	// Send push notification
	go sendNotification(action)

	return nil
}

// sendNotification sends a push notification via the notify dispatcher
func sendNotification(action ClockAction) {
	var message string
	if action == ClockIn {
		message = "Clocked IN to ProTime"
	} else {
		message = "Clocked OUT of ProTime"
	}

	cmd := exec.Command("/home/flisbrix/notify/notify.sh", "protime", message, "ProTime")
	if err := cmd.Run(); err != nil {
		log.Printf("ProTime: Failed to send notification: %v", err)
	}
}

// sendAlreadyNotification sends a notification when already in desired state
func sendAlreadyNotification(action ClockAction) {
	var message string
	if action == ClockIn {
		message = "Already clocked IN to ProTime"
	} else {
		message = "Already clocked OUT of ProTime"
	}

	cmd := exec.Command("/home/flisbrix/notify/notify.sh", "protime", message, "ProTime")
	if err := cmd.Run(); err != nil {
		log.Printf("ProTime: Failed to send already-notification: %v", err)
	}
}

// sendSkipNotification sends a notification when skip is activated
func sendSkipNotification(reason string, duration time.Duration) {
	message := fmt.Sprintf("Skip activated: next clock will be skipped (expires in %v)", duration.Round(time.Minute))

	cmd := exec.Command("/home/flisbrix/notify/notify.sh", "protime", message, "ProTime Skip")
	if err := cmd.Run(); err != nil {
		log.Printf("ProTime: Failed to send skip notification: %v", err)
	}
}

// sendSkippedNotification sends a notification when a clock was skipped
func sendSkippedNotification(action ClockAction, reason string) {
	var actionStr string
	if action == ClockIn {
		actionStr = "IN"
	} else {
		actionStr = "OUT"
	}
	message := fmt.Sprintf("Skipped clock %s (%s)", actionStr, reason)

	cmd := exec.Command("/home/flisbrix/notify/notify.sh", "protime", message, "ProTime Skipped")
	if err := cmd.Run(); err != nil {
		log.Printf("ProTime: Failed to send skipped notification: %v", err)
	}
}

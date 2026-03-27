package main

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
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
	TOTPSecret   string
	Timeout      time.Duration
	Headless     bool
	StepThrough  bool   // pause at each automation step for HTML inspection
	EarliestHour string // "HH:MM" format
	LatestHour   string // "HH:MM" format
	WeekdaysOnly bool
}

func NewProTimeClient(url, username, password, totpSecret, earliestHour, latestHour string, weekdaysOnly bool) *ProTimeClient {
	stepThrough := os.Getenv("PROTIME_STEP") != ""
	// Step-through requires a visible browser
	headless := os.Getenv("PROTIME_DEBUG") == "" && !stepThrough

	return &ProTimeClient{
		URL:          url,
		Username:     username,
		Password:     password,
		TOTPSecret:   totpSecret,
		Timeout:      30 * time.Second,
		Headless:     headless,
		StepThrough:  stepThrough,
		EarliestHour: earliestHour,
		LatestHour:   latestHour,
		WeekdaysOnly: weekdaysOnly,
	}
}

// step pauses execution when StepThrough is enabled so you can inspect the
// browser. It also writes the current page HTML to the working directory.
func (p *ProTimeClient) step(label string, page *rod.Page) {
	if !p.StepThrough {
		return
	}
	html, err := page.HTML()
	if err == nil {
		f, err := os.CreateTemp(".", "protime-step-*.html")
		if err == nil {
			f.WriteString(html)
			f.Close()
			log.Printf("ProTime [STEP] %s — HTML dumped to %s", label, f.Name())
			fmt.Printf("\n    HTML dump: %s\n", f.Name())
		}
	}
	fmt.Printf("\n>>> ProTime [STEP] %s\n>>> Inspect the browser, then press Enter to continue...", label)
	bufio.NewReader(os.Stdin).ReadString('\n')
}

// humanPause sleeps for a random duration in [min, max].
func humanPause(min, max time.Duration) {
	time.Sleep(min + time.Duration(rand.Int63n(int64(max-min+1))))
}

// click hovers over the element, pauses briefly, then clicks — mimicking a human.
func (p *ProTimeClient) click(el *rod.Element) error {
	if err := el.Hover(); err != nil {
		return err
	}
	humanPause(120*time.Millisecond, 380*time.Millisecond)
	return el.Click(proto.InputMouseButtonLeft, 1)
}

// wander moves the mouse to a random viewport position along a quadratic Bézier
// curve that mimics right-handed mouse movement:
//   - The arc bows clockwise (75% of the time) — wrist-pivot bias
//   - Speed follows a smoothstep curve: slow start, fast middle, slow arrival
func (p *ProTimeClient) wander(page *rod.Page) {
	res, err := page.Eval(`() => ({w: window.innerWidth, h: window.innerHeight})`)
	if err != nil {
		return
	}
	w := res.Value.Get("w").Num()
	h := res.Value.Get("h").Num()

	start := page.Mouse.Position()
	end := proto.Point{
		X: rand.Float64() * w,
		Y: rand.Float64() * h * 0.65,
	}

	// Build a control point that is perpendicular to the direction of travel.
	// Rotating the direction vector 90° clockwise gives the natural arc direction
	// for a right-handed wrist pivot.
	dx := end.X - start.X
	dy := end.Y - start.Y
	dist := math.Sqrt(dx*dx + dy*dy)
	if dist < 1 {
		return
	}
	// Perpendicular-clockwise unit vector: (dx,dy) rotated 90° CW → (dy, -dx)
	perpX := dy / dist
	perpY := -dx / dist

	// Arc magnitude: 15–40% of travel distance; clockwise 75% of the time
	arc := dist * (0.15 + rand.Float64()*0.25)
	if rand.Float64() < 0.25 { // 25% counter-clockwise, just enough to not be mechanical
		arc = -arc
	}
	ctrl := proto.Point{
		X: (start.X+end.X)/2 + perpX*arc,
		Y: (start.Y+end.Y)/2 + perpY*arc,
	}

	// Smoothstep easing: t³(6t²−15t+10) maps linear progress to a slow-fast-slow curve
	ease := func(t float64) float64 {
		return t * t * t * (t*(t*6-15) + 10)
	}

	steps := rand.Intn(10) + 8
	i := 0
	page.Mouse.MoveAlong(func() (proto.Point, bool) {
		i++
		t := ease(float64(i) / float64(steps))
		pt := proto.Point{
			X: (1-t)*(1-t)*start.X + 2*(1-t)*t*ctrl.X + t*t*end.X,
			Y: (1-t)*(1-t)*start.Y + 2*(1-t)*t*ctrl.Y + t*t*end.Y,
		}
		return pt, i >= steps
	})
	humanPause(60*time.Millisecond, 180*time.Millisecond)
}

// generateTOTP generates a 6-digit RFC 6238 TOTP code (HMAC-SHA1, 30-second step).
// secret must be a base32-encoded key (as provided by authenticator apps).
func generateTOTP(secret string) (string, error) {
	secret = strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(secret, " ", ""), "-", ""))

	// Decode base32 secret, try without padding first (common for authenticator exports)
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		key, err = base32.StdEncoding.DecodeString(secret)
		if err != nil {
			return "", fmt.Errorf("invalid TOTP secret (expected base32): %w", err)
		}
	}

	// Counter: 30-second intervals since Unix epoch
	counter := uint64(time.Now().Unix()) / 30
	msg := make([]byte, 8)
	binary.BigEndian.PutUint64(msg, counter)

	// HMAC-SHA1
	h := hmac.New(sha1.New, key)
	h.Write(msg)
	hash := h.Sum(nil)

	// Dynamic truncation (RFC 4226 §5.4)
	offset := hash[len(hash)-1] & 0x0f
	code := (uint32(hash[offset]&0x7f) << 24) |
		(uint32(hash[offset+1]) << 16) |
		(uint32(hash[offset+2]) << 8) |
		uint32(hash[offset+3])

	return fmt.Sprintf("%06d", code%1_000_000), nil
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

// performLogin handles the Microsoft AAD login flow (email → Next → password → Sign in)
// including optional TOTP and the "Stay signed in?" prompt.
func (p *ProTimeClient) performLogin(page *rod.Page) error {
	p.step("login page loaded — inspect form fields (name=, id=, type=)", page)
	log.Printf("ProTime: Logging in as %s", p.Username)

	// --- Email ---
	p.wander(page)
	emailField, err := page.Timeout(p.Timeout).Element(`input[name="loginfmt"]`)
	if err != nil {
		return fmt.Errorf("failed to find email field: %w", err)
	}
	if err := emailField.Input(p.Username); err != nil {
		return fmt.Errorf("failed to enter email: %w", err)
	}
	humanPause(300*time.Millisecond, 700*time.Millisecond)

	nextBtn, err := page.Element(`#idSIButton9`)
	if err != nil {
		return fmt.Errorf("failed to find Next button: %w", err)
	}
	if err := p.click(nextBtn); err != nil {
		return fmt.Errorf("failed to click Next: %w", err)
	}
	log.Printf("ProTime: Waiting for password field...")

	// --- Password ---
	// The password field exists in the DOM from the start but is off-screen until
	// after Next is clicked (Microsoft SPA pattern). WaitStable lets the animation settle.
	if err := page.WaitStable(2 * time.Second); err != nil {
		return fmt.Errorf("page not stable after Next: %w", err)
	}
	p.step("after Next — inspect: is the password field visible?", page)

	p.wander(page)
	passwordField, err := page.Timeout(p.Timeout).Element(`input[name="passwd"]`)
	if err != nil {
		return fmt.Errorf("failed to find password field: %w", err)
	}
	if err := passwordField.Input(p.Password); err != nil {
		return fmt.Errorf("failed to enter password: %w", err)
	}
	humanPause(300*time.Millisecond, 800*time.Millisecond)

	signInBtn, err := page.Element(`#idSIButton9`)
	if err != nil {
		return fmt.Errorf("failed to find Sign in button: %w", err)
	}
	if err := p.click(signInBtn); err != nil {
		return fmt.Errorf("failed to click Sign in: %w", err)
	}
	log.Printf("ProTime: Waiting for page after Sign in...")

	if err := page.WaitStable(2 * time.Second); err != nil {
		return fmt.Errorf("page not stable after Sign in: %w", err)
	}
	p.step("after Sign in — inspect: TOTP form? Account picker?", page)

	// --- TOTP/MFA ---
	// Microsoft AAD shows the TOTP page immediately after Sign in.
	// Input id: idTxtBx_SAOTCC_OTC (name="otc"), verify button: #idSubmit_SAOTCC_Continue
	if p.TOTPSecret != "" {
		totpCode, err := generateTOTP(p.TOTPSecret)
		if err != nil {
			return fmt.Errorf("failed to generate TOTP code: %w", err)
		}
		log.Printf("ProTime: Checking for TOTP input field...")
		totpInput, err := page.Timeout(5 * time.Second).Element(`input[name="otc"]`)
		if err != nil {
			log.Printf("ProTime: No TOTP input found (MFA may not be required this session)")
		} else {
			log.Printf("ProTime: Entering TOTP code")
			p.wander(page)
			if err := totpInput.Input(totpCode); err != nil {
				return fmt.Errorf("failed to enter TOTP code: %w", err)
			}
			humanPause(400*time.Millisecond, 900*time.Millisecond)
			verifyBtn, err := page.Element(`#idSubmit_SAOTCC_Continue`)
			if err != nil {
				return fmt.Errorf("failed to find TOTP verify button: %w", err)
			}
			if err := p.click(verifyBtn); err != nil {
				return fmt.Errorf("failed to submit TOTP: %w", err)
			}
			if err := page.WaitStable(2 * time.Second); err != nil {
				return fmt.Errorf("page not stable after TOTP submit: %w", err)
			}
			p.step("after TOTP — inspect: account picker or dashboard?", page)
		}
	}

	// --- Account picker ---
	// After TOTP, Microsoft may show a "Pick an account" page.
	// The tile is identified by data-test-id matching the login email.
	accountTile, err := page.Timeout(5 * time.Second).Element(
		fmt.Sprintf(`div[data-test-id="%s"]`, p.Username),
	)
	if err != nil {
		log.Printf("ProTime: No account picker found, continuing")
	} else {
		log.Printf("ProTime: Selecting account %s", p.Username)
		humanPause(200*time.Millisecond, 500*time.Millisecond)
		if err := p.click(accountTile); err != nil {
			return fmt.Errorf("failed to click account tile: %w", err)
		}
		if err := page.WaitStable(2 * time.Second); err != nil {
			return fmt.Errorf("page not stable after account selection: %w", err)
		}
		p.step("after account selection — inspect: on ProTime dashboard?", page)
	}

	return nil
}

// openBrowser launches a browser, navigates to the ProTime URL, and returns the page.
// The caller is responsible for closing the browser.
// Set PROTIME_CHROME to a Chrome executable path to use the system Chrome instead of
// Rod's downloaded Chromium (required when Azure AD Conditional Access policies enforce
// device compliance, since only the managed system browser carries the right tokens).
func (p *ProTimeClient) openBrowser() (*rod.Browser, *rod.Page, func(), error) {
	l := launcher.New().Headless(p.Headless).Leakless(false)
	if chromePath := os.Getenv("PROTIME_CHROME"); chromePath != "" {
		log.Printf("ProTime: Using Chrome binary: %s", chromePath)
		l = l.Bin(chromePath)
	}
	controlURL, err := l.Launch()
	if err != nil {
		l.Cleanup()
		return nil, nil, nil, fmt.Errorf("failed to launch browser: %w", err)
	}

	browser := rod.New().ControlURL(controlURL)
	if err := browser.Connect(); err != nil {
		l.Cleanup()
		return nil, nil, nil, fmt.Errorf("failed to connect to browser: %w", err)
	}

	// Create a blank page first so we can set the user agent before navigating.
	// Azure AD Conditional Access reads navigator.platform and the User-Agent header
	// to determine device platform; Rod's Chromium reports macOS by default which
	// triggers a policy block. Override to Windows before the first real request.
	page, err := browser.Page(proto.TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		browser.Close()
		l.Cleanup()
		return nil, nil, nil, fmt.Errorf("failed to create blank page: %w", err)
	}

	if err := (proto.NetworkSetUserAgentOverride{
		UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		Platform:  "Win32",
	}).Call(page); err != nil {
		log.Printf("ProTime: Warning - could not set user agent: %v", err)
	}

	if err := page.Navigate(p.URL); err != nil {
		browser.Close()
		l.Cleanup()
		return nil, nil, nil, fmt.Errorf("failed to navigate to ProTime: %w", err)
	}

	if err := page.WaitStable(time.Second); err != nil {
		browser.Close()
		l.Cleanup()
		return nil, nil, nil, fmt.Errorf("page not stable on load: %w", err)
	}

	cleanup := func() {
		browser.Close()
		l.Cleanup()
	}
	return browser, page, cleanup, nil
}

// Clock performs a clock in or out action on ProTime.
// Returns nil if successful or if already in the desired state.
func (p *ProTimeClient) Clock(action ClockAction) error {
	log.Printf("ProTime: Starting clock %s for %s (headless=%v)", action, p.URL, p.Headless)

	// Check if within work hours
	if withinHours, reason := p.isWithinWorkHours(); !withinHours {
		log.Printf("ProTime: Skipping clock %s - %s", action, reason)
		return nil
	}

	_, page, cleanup, err := p.openBrowser()
	if err != nil {
		return err
	}
	defer cleanup()

	if err := p.performLogin(page); err != nil {
		return err
	}

	// Find the clock button and check current status
	log.Printf("ProTime: Looking for clock button...")
	clockBtn, err := page.Timeout(p.Timeout).Element(`[data-testid="clockingWidget_clockInOutBtn"]`)
	if err != nil {
		p.step("clock button NOT found — inspect: check data-testid attributes on the clocking widget", page)
		return fmt.Errorf("failed to find clock button: %w", err)
	}

	p.step("dashboard loaded — clock button found, inspect its text and surrounding HTML before clicking", page)

	// Get button text to determine current clock status
	buttonText, err := clockBtn.Text()
	if err != nil {
		return fmt.Errorf("failed to read clock button text: %w", err)
	}
	buttonText = strings.ToUpper(strings.TrimSpace(buttonText))
	log.Printf("ProTime: Clock button text: %q", buttonText)

	// "CLOCK OUT" means currently clocked IN, "CLOCK IN" means currently clocked OUT
	currentlyClockedIn := strings.Contains(buttonText, "CLOCK OUT")

	if action == ClockIn && currentlyClockedIn {
		log.Printf("ProTime: Already clocked in, skipping")
		go sendAlreadyNotification(action)
		return nil
	}
	if action == ClockOut && !currentlyClockedIn {
		log.Printf("ProTime: Already clocked out, skipping")
		go sendAlreadyNotification(action)
		return nil
	}

	log.Printf("ProTime: Clicking clock button to clock %s", action)
	humanPause(400*time.Millisecond, 1200*time.Millisecond)
	if err := p.click(clockBtn); err != nil {
		return fmt.Errorf("failed to click clock button: %w", err)
	}

	log.Printf("ProTime: Looking for confirm button...")
	confirmBtn, err := page.Timeout(p.Timeout).Element(`[data-testid="clockingWidget_clockNoReason"]`)
	if err != nil {
		return fmt.Errorf("failed to find confirm button: %w", err)
	}

	log.Printf("ProTime: Confirming clock %s action", action)
	humanPause(300*time.Millisecond, 800*time.Millisecond)
	if err := p.click(confirmBtn); err != nil {
		return fmt.Errorf("failed to click confirm button: %w", err)
	}

	if err := page.WaitStable(2 * time.Second); err != nil {
		log.Printf("ProTime: Warning - page not stable after confirm: %v", err)
	}

	log.Printf("ProTime: Clock %s completed successfully", action)

	// Send push notification
	go sendNotification(action)

	return nil
}

// TestLogin performs only the login flow (including TOTP if configured) and
// stops on the landing page. No clocking is performed. Intended for debugging.
// Use PROTIME_STEP=1 to pause and inspect each stage, or PROTIME_DEBUG=1 for a
// visible browser without pauses.
func (p *ProTimeClient) TestLogin() error {
	log.Printf("ProTime: Starting login test for %s (headless=%v)", p.URL, p.Headless)

	_, page, cleanup, err := p.openBrowser()
	if err != nil {
		return err
	}
	defer cleanup()

	if err := p.performLogin(page); err != nil {
		return err
	}

	log.Printf("ProTime: Login test successful — on landing page")
	p.step("landing page — login complete, inspect at will", page)
	return nil
}

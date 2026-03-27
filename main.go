package main

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type GeofenceEvent struct {
	ID        int64     `json:"id"`
	Device    string    `json:"device"`
	Zone      string    `json:"zone"`
	Trigger   string    `json:"trigger"` // "enter" or "exit"
	Latitude  string    `json:"latitude"`
	Longitude string    `json:"longitude"`
	Timestamp time.Time `json:"timestamp"`
}

// PendingClock tracks a pending clock action during grace period
type PendingClock struct {
	Event     GeofenceEvent
	Timer     *time.Timer
	Cancelled bool
}

var (
	db            *sql.DB
	cfg           *Config
	protime       *ProTimeClient
	pendingClocks = make(map[string]*PendingClock) // key: zone
	pendingMu     sync.Mutex
)

func main() {
	clockFlag := flag.String("clock", "", "Run a single ProTime clock action and exit (in or out)")
	loginTest := flag.Bool("login-test", false, "Test ProTime login only (no clocking) and exit")
	flag.Parse()

	var err error

	// Load configuration
	cfg, err = LoadConfig("config.json")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Initialize ProTime client if configured
	if cfg.ProTime != nil && cfg.ProTime.Enabled {
		if cfg.ProTime.Username == "" || cfg.ProTime.Password == "" {
			log.Printf("WARNING: ProTime enabled but PROTIME_USERNAME and/or PROTIME_PASSWORD environment variables not set")
			log.Printf("ProTime integration disabled due to missing credentials")
		} else {
			// WeekdaysOnly defaults to true (safer default)
			weekdaysOnly := true
			// Note: JSON unmarshals missing bool as false, so we treat false as "use default (true)"
			// If user explicitly wants weekends, they should set weekdays_only: false in config

			protime = NewProTimeClient(
				cfg.ProTime.URL,
				cfg.ProTime.Username,
				cfg.ProTime.Password,
				cfg.ProTime.TOTPSecret,
				cfg.ProTime.EarliestHour,
				cfg.ProTime.LatestHour,
				weekdaysOnly,
			)
			log.Printf("ProTime integration enabled for %s", cfg.ProTime.URL)
			log.Printf("Grace period: %v", cfg.GracePeriod)
			log.Printf("Work hours: %s - %s, weekdays only: %v", cfg.ProTime.EarliestHour, cfg.ProTime.LatestHour, weekdaysOnly)
		}
	} else {
		log.Printf("ProTime integration disabled (configure in config.json)")
	}

	// -login-test: verify login only, no clocking
	if *loginTest {
		if protime == nil {
			log.Fatalf("ProTime is not configured or not enabled")
		}
		if err := protime.TestLogin(); err != nil {
			log.Fatalf("ProTime login test failed: %v", err)
		}
		return
	}

	// -clock=in/out: run a single clock action and exit (no server, no DB)
	if *clockFlag != "" {
		if protime == nil {
			log.Fatalf("ProTime is not configured or not enabled")
		}
		var action ClockAction
		switch *clockFlag {
		case "in":
			action = ClockIn
		case "out":
			action = ClockOut
		default:
			log.Fatalf("Invalid -clock value %q — use 'in' or 'out'", *clockFlag)
		}
		if err := protime.Clock(action); err != nil {
			log.Fatalf("ProTime clock %s failed: %v", action, err)
		}
		log.Printf("ProTime clock %s completed", action)
		return
	}

	// Initialize database
	db, err = initDB("geofence.db")
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	defer db.Close()

	// Set up HTTP routes
	http.HandleFunc("/geofancy", handleGeofancy)
	http.HandleFunc("/events", handleListEvents)
	http.HandleFunc("/status", handleStatus)
	http.HandleFunc("/clock", handleManualClock)
	http.HandleFunc("/", handleRoot)

	port := cfg.Port
	if envPort := os.Getenv("PORT"); envPort != "" {
		port = envPort
	}

	log.Printf("Geofence server starting on port %s", port)
	log.Printf("Endpoints:")
	log.Printf("  POST/GET /geofancy - Receive geofence events from EgiGeoZone")
	log.Printf("  GET /events        - List all events")
	log.Printf("  GET /status        - Get current work status")
	log.Printf("  POST /clock        - Manual clock in/out")

	if err := http.ListenAndServe(":"+port, nil); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

func initDB(dbPath string) (*sql.DB, error) {
	database, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}

	createTableSQL := `
	CREATE TABLE IF NOT EXISTS events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		device TEXT NOT NULL,
		zone TEXT NOT NULL,
		trigger TEXT NOT NULL,
		latitude TEXT,
		longitude TEXT,
		timestamp DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_timestamp ON events(timestamp);
	CREATE INDEX IF NOT EXISTS idx_zone ON events(zone);
	`

	_, err = database.Exec(createTableSQL)
	if err != nil {
		return nil, err
	}

	return database, nil
}

func handleGeofancy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "Failed to parse form", http.StatusBadRequest)
		return
	}

	device := getParam(r, "device")
	zone := getParam(r, "id")
	latitude := getParam(r, "latitude")
	longitude := getParam(r, "longitude")
	trigger := normalizeTrigger(r)

	if device == "" {
		device = "unknown"
	}
	if zone == "" {
		http.Error(w, "Missing zone/id parameter", http.StatusBadRequest)
		return
	}
	if trigger == "" {
		http.Error(w, "Missing trigger/entry parameter", http.StatusBadRequest)
		return
	}

	event := GeofenceEvent{
		Device:    device,
		Zone:      zone,
		Trigger:   trigger,
		Latitude:  latitude,
		Longitude: longitude,
		Timestamp: time.Now(),
	}

	if err := storeEvent(event); err != nil {
		log.Printf("Error storing event: %v", err)
		http.Error(w, "Failed to store event", http.StatusInternalServerError)
		return
	}

	log.Printf("Geofence event: device=%s zone=%s trigger=%s", device, zone, trigger)

	// Handle ProTime clocking with grace period
	if protime != nil {
		handleClockWithGracePeriod(event)
	}

	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "OK")
}

// handleClockWithGracePeriod manages the grace period logic
// If an opposite event occurs within the grace period, the clock action is cancelled
func handleClockWithGracePeriod(event GeofenceEvent) {
	pendingMu.Lock()
	defer pendingMu.Unlock()

	pending, exists := pendingClocks[event.Zone]

	if exists && !pending.Cancelled {
		// There's a pending clock action - check if this is the opposite direction
		if pending.Event.Trigger != event.Trigger {
			// Opposite event received within grace period - cancel the pending clock
			pending.Timer.Stop()
			pending.Cancelled = true
			delete(pendingClocks, event.Zone)
			log.Printf("Grace period: Cancelled pending %s (received %s within grace period - likely driving by)",
				pending.Event.Trigger, event.Trigger)
			return
		}
		// Same direction event - ignore (already pending)
		return
	}

	// No pending action - create a new one with grace period timer
	log.Printf("Grace period: Scheduling %s action in %v", event.Trigger, cfg.GracePeriod)

	pc := &PendingClock{
		Event:     event,
		Cancelled: false,
	}

	pc.Timer = time.AfterFunc(cfg.GracePeriod, func() {
		pendingMu.Lock()
		defer pendingMu.Unlock()

		if pc.Cancelled {
			return
		}

		delete(pendingClocks, event.Zone)

		// Grace period expired - execute the clock action
		// enter = arriving at work = clock in
		// exit = leaving work = clock out
		var action ClockAction
		if event.Trigger == "enter" {
			action = ClockIn
		} else {
			action = ClockOut
		}
		log.Printf("Grace period expired: Executing clock %s", action)
		go func() {
			if err := protime.Clock(action); err != nil {
				log.Printf("ProTime clock error: %v", err)
			}
		}()
	})

	pendingClocks[event.Zone] = pc
}

func handleManualClock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if protime == nil {
		http.Error(w, "ProTime not configured", http.StatusServiceUnavailable)
		return
	}

	// Get action from query param: ?action=in or ?action=out
	actionParam := r.URL.Query().Get("action")
	var action ClockAction
	switch actionParam {
	case "in":
		action = ClockIn
	case "out":
		action = ClockOut
	default:
		http.Error(w, "Missing or invalid action parameter (use ?action=in or ?action=out)", http.StatusBadRequest)
		return
	}

	log.Printf("Manual clock %s requested", action)
	go func() {
		if err := protime.Clock(action); err != nil {
			log.Printf("ProTime manual clock error: %v", err)
		}
	}()

	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "Clock %s action triggered", action)
}

func getParam(r *http.Request, name string) string {
	val := r.URL.Query().Get(name)
	if val == "" {
		val = r.FormValue(name)
	}
	return val
}

func normalizeTrigger(r *http.Request) string {
	entry := getParam(r, "entry")
	if entry == "1" {
		return "enter"
	}
	if entry == "0" {
		return "exit"
	}

	trigger := strings.ToLower(getParam(r, "trigger"))
	switch trigger {
	case "enter", "entering", "1":
		return "enter"
	case "exit", "exiting", "leaving", "0":
		return "exit"
	}

	direction := strings.ToLower(getParam(r, "direction"))
	switch direction {
	case "enter", "entering", "1":
		return "enter"
	case "exit", "exiting", "leaving", "0":
		return "exit"
	}

	return ""
}

func storeEvent(event GeofenceEvent) error {
	_, err := db.Exec(
		"INSERT INTO events (device, zone, trigger, latitude, longitude, timestamp) VALUES (?, ?, ?, ?, ?, ?)",
		event.Device, event.Zone, event.Trigger, event.Latitude, event.Longitude, event.Timestamp,
	)
	return err
}

func handleListEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	zone := r.URL.Query().Get("zone")
	limit := r.URL.Query().Get("limit")
	if limit == "" {
		limit = "50"
	}

	var rows *sql.Rows
	var err error

	if zone != "" {
		rows, err = db.Query(
			"SELECT id, device, zone, trigger, latitude, longitude, timestamp FROM events WHERE zone = ? ORDER BY timestamp DESC LIMIT ?",
			zone, limit,
		)
	} else {
		rows, err = db.Query(
			"SELECT id, device, zone, trigger, latitude, longitude, timestamp FROM events ORDER BY timestamp DESC LIMIT ?",
			limit,
		)
	}

	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var events []GeofenceEvent
	for rows.Next() {
		var e GeofenceEvent
		if err := rows.Scan(&e.ID, &e.Device, &e.Zone, &e.Trigger, &e.Latitude, &e.Longitude, &e.Timestamp); err != nil {
			continue
		}
		events = append(events, e)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(events)
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	zone := r.URL.Query().Get("zone")
	if zone == "" {
		zone = "work"
	}

	var event GeofenceEvent
	err := db.QueryRow(
		"SELECT id, device, zone, trigger, latitude, longitude, timestamp FROM events WHERE zone = ? ORDER BY timestamp DESC LIMIT 1",
		zone,
	).Scan(&event.ID, &event.Device, &event.Zone, &event.Trigger, &event.Latitude, &event.Longitude, &event.Timestamp)

	// Check if there's a pending clock action
	pendingMu.Lock()
	pending, hasPending := pendingClocks[zone]
	var pendingAction string
	if hasPending && !pending.Cancelled {
		pendingAction = pending.Event.Trigger
	}
	pendingMu.Unlock()

	status := struct {
		Zone          string          `json:"zone"`
		AtWork        bool            `json:"at_work"`
		LastEvent     *GeofenceEvent  `json:"last_event,omitempty"`
		PendingAction string          `json:"pending_action,omitempty"`
		ProTimeEnabled bool           `json:"protime_enabled"`
	}{
		Zone:           zone,
		AtWork:         false,
		PendingAction:  pendingAction,
		ProTimeEnabled: protime != nil,
	}

	if err == nil {
		status.LastEvent = &event
		status.AtWork = event.Trigger == "enter"
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	protimeStatus := "disabled"
	if protime != nil {
		protimeStatus = fmt.Sprintf("enabled (%s)", cfg.ProTime.URL)
	}

	w.Header().Set("Content-Type", "text/html")
	fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head><title>Geofence Server</title></head>
<body>
<h1>Geofence Server</h1>
<p><strong>ProTime integration:</strong> %s</p>
<p><strong>Grace period:</strong> %v</p>
<h2>Endpoints</h2>
<ul>
<li><code>POST/GET /geofancy</code> - Receive geofence events from EgiGeoZone</li>
<li><code>GET /events</code> - List all events (optional: ?zone=work&amp;limit=50)</li>
<li><code>GET /status</code> - Get current work status (optional: ?zone=work)</li>
<li><code>POST /clock</code> - Manual clock in/out trigger</li>
</ul>
<h2>EgiGeoZone Configuration</h2>
<p>In EgiGeoZone, set up a webhook with:</p>
<ul>
<li>URL: <code>http://YOUR_SERVER:8080/geofancy</code></li>
<li>Method: GET or POST</li>
</ul>
</body>
</html>`, protimeStatus, cfg.GracePeriod)
}

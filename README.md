# Geofence Server

A Go server that receives geofence events from mobile apps and automatically clocks you in/out of [ProTime](https://www.protime.eu/) when you arrive at or leave work.

## Features

- **Geofence Integration**: Receives events from [EgiGeoZone](https://play.google.com/store/apps/details?id=de.egi.geofence) (Android) or other apps supporting the FHEM Geofancy protocol
- **ProTime Automation**: Automatically clocks you in when entering your work zone and out when leaving
- **Grace Period**: Configurable delay (default 2 minutes) to prevent false clock-ins when driving past your office
- **Sanity Checks**:
  - Won't clock in if already clocked in (and vice versa)
  - Weekdays only (configurable)
  - Configurable work hours (default 06:30 - 21:30)
- **Event Logging**: SQLite database stores all geofence events with timestamps

## Installation

### Prerequisites

- Go 1.21 or later
- Chrome/Chromium browser (Rod will auto-download if not present)

### Build

```bash
git clone https://github.com/YOUR_USERNAME/geofence-server.git
cd geofence-server
go build -o geofence-server .
```

## Configuration

Copy the sample config and edit it:

```bash
cp config.sample.json config.json
```

```json
{
  "port": "8080",
  "grace_period_seconds": 120,
  "protime": {
    "enabled": true,
    "url": "https://YOURCOMPANY.myprotime.eu/",
    "username": "your_username",
    "password": "your_password",
    "earliest_hour": "06:30",
    "latest_hour": "21:30",
    "weekdays_only": true
  }
}
```

### Configuration Options

| Option | Description | Default |
|--------|-------------|---------|
| `port` | HTTP server port | `8080` |
| `grace_period_seconds` | Delay before clocking to filter drive-by events | `120` |
| `protime.enabled` | Enable ProTime integration | `false` |
| `protime.url` | Your ProTime instance URL | - |
| `protime.username` | ProTime login email | - |
| `protime.password` | ProTime login password | - |
| `protime.earliest_hour` | Earliest time to allow clocking | `06:30` |
| `protime.latest_hour` | Latest time to allow clocking | `21:30` |
| `protime.weekdays_only` | Only clock on weekdays | `true` |

### Environment Variables

Credentials can also be set via environment variables (overrides config file):

```bash
export PROTIME_USERNAME="your_username"
export PROTIME_PASSWORD="your_password"
```

## Usage

### Running the Server

```bash
./geofence-server
```

With debug mode (visible browser window):

```bash
PROTIME_DEBUG=1 ./geofence-server
```

### API Endpoints

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/geofancy` | GET/POST | Receive geofence events from EgiGeoZone |
| `/events` | GET | List all events (`?zone=work&limit=50`) |
| `/status` | GET | Get current status (`?zone=work`) |
| `/clock` | POST | Manual clock trigger (`?action=in` or `?action=out`) |

### EgiGeoZone Setup

1. Install [EgiGeoZone](https://play.google.com/store/apps/details?id=de.egi.geofence) on your Android phone
2. Create a zone around your office named `work`
3. Configure the webhook:
   - **URL**: `http://YOUR_SERVER:8080/geofancy`
   - **Method**: GET or POST

### Testing

```bash
# Simulate arriving at work
curl "http://localhost:8080/geofancy?id=work&entry=1&device=phone"

# Simulate leaving work
curl "http://localhost:8080/geofancy?id=work&entry=0&device=phone"

# Check status
curl "http://localhost:8080/status?zone=work"

# Manual clock in/out
curl -X POST "http://localhost:8080/clock?action=in"
curl -X POST "http://localhost:8080/clock?action=out"
```

## Deployment (Ubuntu with systemd)

1. Copy files to your server:
   ```bash
   scp geofence-server config.json user@server:/home/user/geofence-server/
   ```

2. Edit and install the systemd service:
   ```bash
   # Edit geofence-server.service - replace YOUR_USER and credentials
   sudo cp geofence-server.service /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable geofence-server
   sudo systemctl start geofence-server
   ```

3. Check logs:
   ```bash
   sudo journalctl -u geofence-server -f
   ```

## How It Works

1. **Geofence Event Received**: EgiGeoZone sends an HTTP request when you enter/exit a zone
2. **Grace Period Starts**: Server waits 2 minutes before taking action
3. **Drive-by Detection**: If opposite event occurs within grace period (enter→exit), action is cancelled
4. **Sanity Check**: Verifies it's a weekday, within work hours, and you're not already clocked in/out
5. **ProTime Automation**: Opens headless browser, logs in, and clicks the clock button

## License

MIT

# Anvil

Self-hosted, subscription-free Go toolkit and Wi-Fi sync server for **Withings Body Smart (WBS13)** smart scales, built for effortless deployment on **TrueNAS SCALE** (Docker) and **Apple Health** sync.

Based on the open-source firmware patches and protocol research from [YourOwnWeigh](https://github.com/tomanthony/YourOwnWeigh) (MIT License).

## Components

1. **`anvil-cli`** (`cmd/anvil-cli`) — macOS/Linux laptop tool over Bluetooth LE:
   - Scans and probes your Body Smart (`WBS13`) over BLE.
   - Downloads stock `v1311` firmware from Withings' CDN, applies the verified YOW `v103` patch recipe, and checks all TLV headers, CRCs, and SHA-256 digests.
   - Flashes `v103` over BLE OTA with safety checks and progress reporting.
   - Configures your custom server hostname (`http` or `https`), 2.4 GHz Wi-Fi credentials, clock/timezone, sends Complete Setup, and optionally auto-enrolls the scale into `anvil-server`.
2. **`anvil-server`** (`cmd/anvil-server`) — pure-Go (`CGO_ENABLED=0`) server + Web UI + SQLite:
   - Implements the Withings WBS13 Wi-Fi sync protocol (`/once`, `/session`, `/measure`, `/v2/screen`, `/v2/summary`, `/v2/measure`, `/v2/feature`, `/v2/event`) including household user roster sync (`cs="2,1,3"` for weight, body composition, and heart rate).
   - Embedded Web Dashboard UI for viewing trends, managing household users, assigning unassigned readings, enrolling scales, and inspecting the live sync audit log.
   - REST API (`/api/users/{user}/readings`, `/weights`) and YourOwnWeigh-compatible **Apple Health** iOS Shortcut sync queue (`/api/users/{user}/health-sync/next` & `/ack`).

## Quick Start

### 1. Build Locally & Pull Firmware Archive (Git LFS)

Stock and patched firmware images for all 6 supported Withings scale models (`WBS02`, `WBS03`, `WBS04`, `WBS05`, `WBS06`, `WBS13`) are archived in `firmware/` via Git LFS so `anvil-cli` works completely offline even if upstream repositories or CDNs are unavailable:

```sh
git lfs pull
go build -o bin/anvil-cli ./cmd/anvil-cli
CGO_ENABLED=0 go build -o bin/anvil-server ./cmd/anvil-server
```

### 2. Probe & Flash Your Body Smart (WBS13)

Put the scale into Bluetooth setup mode ("Pair to the Withings app") and run:

```sh
./bin/anvil-cli probe
./bin/anvil-cli flash
```

After the scale reboots and displays the startup smiley face, put it back into setup mode to reveal its device secret and configure Wi-Fi + your server:

```sh
./bin/anvil-cli setup \
  --host YOUR_SERVER_HOST_OR_IP \
  --transport http \
  --ssid "YOUR_24GHZ_WIFI" \
  --password "YOUR_WIFI_PASSWORD" \
  --enroll-url "http://YOUR_SERVER_IP:8080" \
  --admin-password "YOUR_ADMIN_PASSWORD" \
  --complete
```

*(You can also run `./bin/anvil-cli wizard` for an interactive walkthrough.)*

### 3. Deploy `anvil-server` on TrueNAS SCALE

Multi-arch (`linux/amd64` and `linux/arm64`) Docker images are built and published automatically to GitHub Container Registry on every merge to `main`:

```sh
docker pull ghcr.io/ianmarmour/anvil:latest
```

See [deploy/truenas/README.md](deploy/truenas/README.md) and [deploy/truenas/docker-compose.yml](deploy/truenas/docker-compose.yml) for TrueNAS SCALE Custom App YAML setup.

### 4. Sync to Apple Health

See [connectors/apple-health/README.md](connectors/apple-health/README.md) to generate and install the **Anvil Health Sync** iOS Shortcut.

## Development & Verification

See [AGENTS.md](AGENTS.md) for Go standards. Run before committing:

```sh
gofmt -s -w .
go vet ./...
go test -race ./...
```

## Attribution & License

MIT License. WBS13 firmware patch recipe (`internal/firmware/recipes/WBS13.json`), WPP protocol documentation, and Apple Health Shortcut format are derived from [YourOwnWeigh](https://github.com/tomanthony/YourOwnWeigh) (Copyright © 2026 Tom Anthony and YourOwnWeigh contributors, MIT License).

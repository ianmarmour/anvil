# Anvil

A self-hosted Go toolkit and local Wi-Fi sync server for **Withings smart scales**. Anvil removes the need for a Withings cloud account or paid subscription, keeping your household's weight, body composition, and heart rate measurements on your own hardware in SQLite alongside a built-in web dashboard and REST API.

Out of the box, Anvil provides free, automatic synchronization to **Apple Health** via generated iOS Shortcuts (logging Weight, Body Fat %, Lean Body Mass, BMI, and Heart Rate), with plans to support additional health platforms such as Android Health Connect in the future. Verified firmware patch recipes and offline images are included for six Withings scale models (`WBS02`, `WBS03`, `WBS04`, `WBS05`, `WBS06`, and `WBS13`); end-to-end BLE flashing, provisioning, and live Wi-Fi sync are currently tested on the **Body Smart (`WBS13`)**.

![Anvil Dashboard](docs/images/dashboard.png)

Based on firmware patches and protocol research from [YourOwnWeigh](https://github.com/tomanthony/YourOwnWeigh) (MIT License).

## Quick Start

### 1. Run `anvil-server` (Docker)

Multi-arch (`linux/amd64`, `linux/arm64`) images publish automatically to GHCR on every merge to `main`:

```sh
docker compose up -d
```

See [docker-compose.yml](docker-compose.yml) and [docs/docker.md](docs/docker.md) for ports, environment variables, reverse-proxy HTTPS setup, and upgrades. Once running, open the Web UI, set your password, and create your household user(s).

### 2. Build `anvil-cli` & Pull Archived Firmware (Git LFS)

Stock and patched firmware images for all 6 supported Withings scale models (`WBS02`–`WBS06`, `WBS13`) are archived in `firmware/` via Git LFS for offline use:

```sh
git lfs pull
go build -o bin/anvil-cli ./cmd/anvil-cli
```

### 3. Flash & Provision Your Body Smart (WBS13)

Hold the button on the back of the scale for ~3 seconds until Bluetooth pairing appears, then flash YOW `v103`:

```sh
./bin/anvil-cli probe
./bin/anvil-cli flash
```

*(On macOS, prefix BLE commands with `sudo` if CoreBluetooth reports the adapter as powered off.)*

After the scale reboots, put it back into Bluetooth setup mode to configure your server, Wi-Fi, timezone, and auto-enroll it into `anvil-server`:

```sh
./bin/anvil-cli setup \
  --host YOUR_SERVER_HOST_OR_IP \
  --transport http \
  --ssid "YOUR_24GHZ_WIFI" \
  --password "YOUR_WIFI_PASSWORD" \
  --enroll-url "http://YOUR_SERVER_HOST_OR_IP" \
  --admin-password "YOUR_ADMIN_PASSWORD" \
  --complete
```

*(Or run `./bin/anvil-cli wizard` for an interactive walkthrough.)*

### 4. Sync to Apple Health

Generate and sign the **Anvil Health Sync** iOS Shortcut (logs Weight, Body Fat %, Lean Body Mass, BMI, and Heart Rate) on macOS:

```sh
./bin/anvil-cli shortcut --url http://YOUR_SERVER_HOST_OR_IP --user IAN
```

1. Double-click `Anvil Health Sync.shortcut` (or AirDrop it to your iPhone) to import it into Apple Shortcuts.
2. Paste your Anvil Sync/Admin API password into the **API Password** box and run it once to grant Health permissions.

See [docs/apple-health.md](docs/apple-health.md) for detailed iPhone setup, multi-user shortcuts, and automatic recurring sync automations.

## Screenshots

| Scales & Sync Log | API & Integrations |
| --- | --- |
| ![Scales and Sync Log](docs/images/scales.png) | ![API Endpoints and Passwords](docs/images/api.png) |

## Development

See [AGENTS.md](AGENTS.md) for Go standards. Before committing:

```sh
gofmt -s -w .
go vet ./...
go test -race ./...
```

## License & Attribution

MIT License. Firmware patch recipes, WPP protocol documentation, and Apple Health Shortcut structure are derived from [YourOwnWeigh](https://github.com/tomanthony/YourOwnWeigh) (Copyright © 2026 Tom Anthony and contributors, MIT License).

# Deploying with Docker

`anvil-server` is published automatically as a multi-architecture Docker image (`linux/amd64` and `linux/arm64`) to GitHub Container Registry on every merge to `main`:

```sh
ghcr.io/ianmarmour/anvil:latest
```

## Quick Start (Docker Compose)

Run using the included [docker-compose.yml](../docker-compose.yml):

```sh
docker compose up -d
```

Verify the server is healthy:

```sh
curl http://localhost/health
# {"database":"ready","ok":true}
```

Open the Web UI in your browser to create your admin password and add your household users.

## Ports & Networking

Withings scales only connect on **port `80` (HTTP)** or **port `443` (HTTPS)** — they cannot connect to a custom port like `8080`.

- **Direct LAN HTTP:** Map host port `80` to container port `8080` (`- "80:8080"`) and provision your scale with `--host <YOUR_SERVER_IP> --transport http`.
- **HTTPS via Reverse Proxy (Recommended for Remote / Apple Health Sync):** Keep `- "8080:8080"` on the container and terminate TLS on port `443` using Caddy, Traefik, or Nginx Proxy Manager forwarding to `http://<SERVER_IP>:8080`. Provision your scale with `--host scale.yourdomain.com --transport https`.

## Configuration

| Environment Variable | Default | Description |
| --- | --- | --- |
| `ANVIL_LISTEN` | `:8080` | Address and port the HTTP server binds inside the container. |
| `ANVIL_DB` | `/data/anvil.db` | Path to the SQLite database file (mount `/data` as a persistent volume). |
| `ANVIL_ADMIN_PASSWORD` | *(unset)* | Optional initial admin password (min 8 chars) set on first boot if none exists. |
| `ANVIL_SYNC_PASSWORD` | *(unset)* | Optional separate password for the Apple Health & Readings API (defaults to the admin password). |
| `TZ` | `UTC` | Container time zone (e.g., `America/Los_Angeles`). |

## Pulling Updates

Your database, users, enrolled scales, and passwords are stored in the `/data` volume and preserved across upgrades:

```sh
docker compose pull
docker compose up -d
```

## Private GHCR Package Authentication

If your GHCR package is private, authenticate Docker using a **GitHub Classic Personal Access Token** (`ghp_...`) with the `read:packages` scope:

```sh
echo "<GITHUB_CLASSIC_PAT>" | docker login ghcr.io -u <GITHUB_USERNAME> --password-stdin
```

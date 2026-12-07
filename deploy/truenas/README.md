# Deploying Anvil on TrueNAS SCALE

`anvil-server` is automatically built and published as a multi-arch (`linux/amd64`, `linux/arm64`) pure-Go (`CGO_ENABLED=0`) container image on GitHub Container Registry:

```text
ghcr.io/ianmarmour/anvil:latest
```

## 1. Deploy in TrueNAS SCALE

1. Create a dataset for persistent storage (for example `/mnt/tank/apps/anvil/data`) and grant UID `10001` read/write access (or make it writable by the container user).
2. In the TrueNAS SCALE UI, open **Apps → Discover Apps → Custom App (Install via YAML)**.
3. Paste [`docker-compose.yml`](docker-compose.yml), update the volume path to your dataset, set `TZ` and `ANVIL_ADMIN_PASSWORD`, and click **Install**.

*(Note: If the repository or GHCR package is private, either make the `anvil` package public under your GitHub repository's **Packages → Package settings**, or authenticate TrueNAS Docker to `ghcr.io` with a GitHub PAT that has `read:packages`.)*

## 2. Networking Note (Port 80 / 443)

Withings WBS13 firmware only connects on **port 80 (HTTP)** or **port 443 (HTTPS)** and enforces a **48-character** hostname limit:

- **Behind a Reverse Proxy (Recommended for Apple Health & HTTPS):** Point a short local or public domain (e.g., `scale.yourdomain.com`) at your reverse proxy (Caddy, Nginx Proxy Manager, or Traefik) terminating TLS on port `443` and forwarding to `http://YOUR_TRUENAS_IP:8080`. Configure the scale with `--host scale.yourdomain.com --transport https`.
- **Direct LAN HTTP:** If you don't use a reverse proxy, map port `80:8080` on a free IP on TrueNAS SCALE (move the TrueNAS Web UI off port 80 or assign a second IP alias) and configure the scale with `--host YOUR_SERVER_IP --transport http`.

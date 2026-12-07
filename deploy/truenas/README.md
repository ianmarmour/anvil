# Deploying Anvil on TrueNAS SCALE

`anvil-server` is compiled as a pure-Go (`CGO_ENABLED=0`) static Linux binary with an embedded SQLite database and Web UI.

## 1. Build the Linux Docker Image

From your Mac (supports both `linux/amd64` for x86 TrueNAS boxes and `linux/arm64`):

```sh
docker buildx build --platform linux/amd64 -t anvil-server:latest --load .
```

To transfer the image directly to TrueNAS SCALE without a registry:

```sh
docker save anvil-server:latest | gzip > anvil-server.tar.gz
scp anvil-server.tar.gz truenas_admin@YOUR_TRUENAS_IP:/tmp/
ssh truenas_admin@YOUR_TRUENAS_IP "sudo docker load -i /tmp/anvil-server.tar.gz"
```

## 2. Deploy in TrueNAS SCALE

1. Create a dataset for persistent storage (for example `/mnt/tank/apps/anvil`) owned by UID `10001` (or grant read/write permissions).
2. In the TrueNAS SCALE UI, open **Apps → Discover Apps → Custom App (Install via YAML)**.
3. Paste [`docker-compose.yml`](docker-compose.yml), update the volume path to your dataset, set `TZ` and `ANVIL_ADMIN_PASSWORD`, and deploy.

## 3. Networking Note (Port 80 / 443)

Withings WBS13 firmware only connects on **port 80 (HTTP)** or **port 443 (HTTPS)** and enforces a **48-character** hostname limit:

- **Behind a Reverse Proxy (Recommended for Apple Health & HTTPS):** Point a short local or public domain (e.g., `scale.yourdomain.com`) at your reverse proxy (Caddy, Nginx Proxy Manager, or Traefik) terminating TLS on port `443` and forwarding to `http://YOUR_TRUENAS_IP:8080`. Configure the scale with `--host scale.yourdomain.com --transport https`.
- **Direct LAN HTTP:** If you don't use a reverse proxy, map port `80:8080` on a free IP on TrueNAS SCALE (note: move TrueNAS Web UI off port 80 or assign a second IP alias) and configure the scale with `--host YOUR_SERVER_IP --transport http`.

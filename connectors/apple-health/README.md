# Apple Health Sync Connector

Anvil exposes a YourOwnWeigh-compatible Apple Health Sync API (`/api/users/<USER>/health-sync/next` and `/ack`).

## Setup on macOS + iPhone

1. Generate the signed iOS Shortcut on your Mac using `anvil-cli`:
   ```sh
   go run ./cmd/anvil-cli shortcut --url http://YOUR-TRUENAS-IP --user IAN
   ```
   *(Or `./bin/anvil-cli shortcut --url http://YOUR-TRUENAS-IP --user IAN` if you have already built `bin/anvil-cli`.)*
2. Double-click `connectors/apple-health/Anvil Health Sync.shortcut` to import it into Apple Shortcuts (iCloud Sync copies it to your iPhone automatically).
3. Edit the first three **Text** actions if needed:
   - **Server URL:** Your `anvil-server` URL (e.g., `https://scale.yourdomain.com` or `http://192.168.1.2`, no trailing slash).
   - **API Password:** Your Anvil Sync API password (or Admin password if no separate sync password is set).
   - **User ID or Short Name:** Your 3-letter tag (e.g., `IAN`) or numeric user ID.
4. Run the shortcut on your **iPhone** once and grant Health write permission for **Weight**, **Body Fat Percentage**, **Lean Body Mass**, **Body Mass Index**, and **Heart Rate**.
5. Optional: Create an iPhone **Personal Automation** (e.g., Time of Day → Daily → Run Immediately) to sync automatically every morning.

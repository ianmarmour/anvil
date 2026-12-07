# Apple Health & Automatic iPhone Sync

Anvil exposes a YourOwnWeigh-compatible Apple Health sync queue (`/api/users/<USER>/health-sync/next` and `/ack`) that imports each weigh-in into Apple Health without duplicates.

## Synced Metrics

For each Body Smart (`WBS13`) weigh-in, the iOS Shortcut logs all 5 native Apple Health metrics whenever present:

- **Weight** (`kg`, displayed in lb or kg according to your iPhone locale)
- **Body Fat Percentage** (`%`)
- **Lean Body Mass** (`kg`, from fat-free mass)
- **Body Mass Index (BMI)** (computed from weight and user height)
- **Heart Rate** (`bpm`, automatically paired from the scale's heart-rate group)

*(Additional scale metrics such as Muscle Mass, Bone Mass, Water, Visceral Fat, and BMR remain available in the Anvil Web UI and REST API.)*

## 1. Build & Sign the Shortcut (macOS)

Generate a signed `.shortcut` file on your Mac using `anvil-cli`:

```sh
./bin/anvil-cli shortcut --url http://YOUR_SERVER_IP --user IAN
```

*(You can run this again with `--user MOL --out "Molly Health Sync.shortcut"` for additional household members.)*

## 2. Import & Test on iPhone

1. Double-click `Anvil Health Sync.shortcut` on your Mac to add it to **Shortcuts** (iCloud syncs it to your iPhone automatically), or **AirDrop** the file directly to your iPhone.
2. Open the shortcut in the **Shortcuts** app and edit the three **Text** boxes at the top:
   - **Server URL:** Your Anvil server URL (e.g., `http://192.168.1.2` or `https://scale.yourdomain.com`, no trailing slash).
   - **API Password:** Your Anvil Sync API password (or Admin password if no separate sync password is set).
   - **User ID or Short Name:** Your 3-letter tag (e.g., `IAN`) or numeric user ID.
3. Run **Anvil Health Sync** once on your iPhone (on home Wi-Fi if using a LAN IP) and tap **Always Allow** when iOS asks for network access and Apple Health write permissions for all 5 metrics.

Imported weigh-ins immediately flip from **Pending** to **Synced** in the Anvil dashboard.

## 3. Set Up Automatic Recurring Sync

### Daily Time-of-Day Automation
1. On your iPhone, open **Shortcuts → Automation → `+` → Time of Day**.
2. Pick a time you are normally awake and on home Wi-Fi (e.g., `8:30 AM`), leave **Repeat** set to **Daily**.
3. Select **Run Immediately** and optionally turn off **Notify When Run**, then tap **Next**.
4. Select **Anvil Health Sync** and tap **Done**.

### Sync Whenever You Open Apple Health (Recommended Backup)
iOS locks the Apple Health database while your iPhone screen is locked, so a Time-of-Day automation can only write Health samples when your phone is unlocked. Adding an App automation guarantees your latest weigh-in always appears the moment you check Apple Health:

1. In **Shortcuts → Automation**, tap **`+` → App**.
2. Choose **Health**, select **Is Opened** and **Run Immediately**, then tap **Next**.
3. Select **Anvil Health Sync** and tap **Done**.

Because Anvil tracks acknowledged readings server-side, running the shortcut multiple times a day is completely idempotent and never creates duplicate Health entries.

*(Tip: If you use a LAN IP and want the automation to stay silent while you're away from home Wi-Fi, delete the **Show Alert ("Anvil Sync Failed")** action inside the shortcut.)*

## Re-Importing Past Weigh-Ins

If you ever need to re-sync past readings for a user, open the **Apple Health** tab in the Anvil Web UI, select the user, and click **Reset Apple Health Sync Queue For User**, then run the shortcut again.

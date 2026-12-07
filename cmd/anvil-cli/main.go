package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ianmarmour/anvil/internal/ble"
	"github.com/ianmarmour/anvil/internal/firmware"
	"github.com/ianmarmour/anvil/internal/shortcut"
	"github.com/ianmarmour/anvil/internal/tz"
	"github.com/ianmarmour/anvil/internal/wpp"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "scan":
		err = cmdScan(ctx, os.Args[2:])
	case "probe":
		err = cmdProbe(ctx, os.Args[2:])
	case "firmware":
		err = cmdFirmware(ctx, os.Args[2:])
	case "flash":
		err = cmdFlash(ctx, os.Args[2:])
	case "setup":
		err = cmdSetup(ctx, os.Args[2:])
	case "wizard":
		err = cmdWizard(ctx, os.Args[2:])
	case "shortcut":
		err = cmdShortcut(ctx, os.Args[2:])
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`anvil-cli — Withings Body Smart (WBS13) firmware patcher & BLE setup tool

Usage:
  anvil-cli <command> [flags]

Commands:
  scan       Scan for nearby Withings Body Smart (WBS13) scales over BLE
  probe      Connect and read scale model, MAC, firmware version, and settings
  firmware   Download stock WBS13 v1311 and build verified YOW v103 firmware
  flash      Flash verified YOW v103 firmware to a WBS13 scale over BLE OTA
  setup      Configure owner server, Wi-Fi, clock, Complete Setup, and enroll
  wizard     Interactive step-by-step setup guide for a WBS13 scale
  shortcut   Build and sign the Apple Health Sync iOS Shortcut (macOS)

Run 'anvil-cli <command> -h' for command flags.`)
}

func defaultCacheDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".anvil"
	}
	return filepath.Join(home, ".anvil")
}

func cmdScan(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	timeout := fs.Duration("timeout", 10*time.Second, "BLE scan duration")
	if err := fs.Parse(args); err != nil {
		return err
	}

	adapter, err := ble.New()
	if err != nil {
		return err
	}
	fmt.Printf("Scanning for Withings scales over BLE for %s...\n", *timeout)
	fmt.Println("(Tip: hold the button on the back of your Body Smart for ~3 seconds until Bluetooth pairing appears.)")
	devices, err := adapter.Scan(ctx, *timeout, func(d ble.Device) {
		tag := ""
		if d.HasWBS13 {
			tag = " [WBS13 service]"
		}
		fmt.Printf("  Found: %-18s  RSSI=%-4d  ID=%s%s\n", d.Name, d.RSSI, d.AddressStr, tag)
	})
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		fmt.Println("No Withings scales discovered.")
	} else {
		fmt.Printf("\nDiscovered %d scale(s).\n", len(devices))
	}
	return nil
}

func connectAndProbe(ctx context.Context, adapter *ble.Adapter, deviceFilter string, scanTimeout time.Duration) (*wpp.Session, *wpp.Identity, error) {
	fmt.Printf("Scanning for Body Smart (WBS13) (timeout %s)...\n", scanTimeout)
	dev, err := adapter.ScanFirst(ctx, scanTimeout, deviceFilter)
	if err != nil {
		return nil, nil, err
	}
	fmt.Printf("Found %s (%s, RSSI %d)\n", dev.Name, dev.AddressStr, dev.RSSI)

	session, err := adapter.Connect(ctx, *dev, func(msg string) {
		fmt.Println(" ", msg)
	})
	if err != nil {
		return nil, nil, err
	}
	fmt.Println("  Probing scale identity...")
	id, err := session.Probe(ctx)
	if err != nil {
		_ = session.Close()
		return nil, nil, err
	}
	return session, id, nil
}

func printIdentity(id *wpp.Identity, showSecret bool) {
	fmt.Println()
	fmt.Println("Scale Identity:")
	fmt.Printf("  Model:              %s (%s)\n", id.Model, id.Name)
	fmt.Printf("  MAC Address:        %s\n", formatMAC(id.MAC))
	fmt.Printf("  Firmware Version:   %d", id.FirmwareVersion)
	if id.OwnerFirmware {
		fmt.Println(" (YOW owner firmware)")
	} else if id.FirmwareVersion == wpp.WBS13StockVersion {
		fmt.Println(" (stock Withings firmware — ready to flash YOW v103)")
	} else {
		fmt.Println(" (unrecognized version)")
	}
	fmt.Printf("  Bootloader Version: %d\n", id.BootloaderVersion)
	fmt.Printf("  Hardware Version:   0x%06X\n", id.HardwareVersion)
	fmt.Printf("  Negotiated BLE MTU: %d bytes\n", id.NegotiatedMTU)
	fmt.Printf("  Supported WBS13:    %v\n", id.SupportedWBS13)
	if id.Secret == "" {
		fmt.Println("  Device Secret:      (hidden by stock firmware — exposed automatically after flashing YOW v103)")
	} else if showSecret {
		fmt.Printf("  Device Secret:      %s\n", id.Secret)
	} else {
		fmt.Printf("  Device Secret:      available (%s...%s; pass --show-secret to print full value)\n", id.Secret[:4], id.Secret[len(id.Secret)-4:])
	}
}

func formatMAC(mac string) string {
	if len(mac) != 12 {
		return mac
	}
	return fmt.Sprintf("%s:%s:%s:%s:%s:%s", mac[0:2], mac[2:4], mac[4:6], mac[6:8], mac[8:10], mac[10:12])
}

func cmdProbe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	deviceID := fs.String("device", "", "Optional BLE device address/UUID filter")
	timeout := fs.Duration("timeout", 20*time.Second, "BLE scan timeout")
	showSecret := fs.Bool("show-secret", false, "Print full 16-hex device secret (only available on YOW firmware)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	adapter, err := ble.New()
	if err != nil {
		return err
	}
	session, id, err := connectAndProbe(ctx, adapter, *deviceID, *timeout)
	if err != nil {
		return err
	}
	defer session.Close()

	printIdentity(id, *showSecret)

	if id.SupportedWBS13 && id.OwnerFirmware {
		if target, err := session.Server(ctx); err == nil {
			if target.Unset {
				fmt.Println("  Owner Server:       (not configured)")
			} else {
				fmt.Printf("  Owner Server:       %s://%s\n", target.Transport, target.Host)
			}
		}
		if ssid, unset, err := session.WiFi(ctx); err == nil {
			if unset || ssid == "" {
				fmt.Println("  Wi-Fi SSID:         (not configured)")
			} else {
				fmt.Printf("  Wi-Fi SSID:         %s\n", ssid)
			}
		}
	}
	return nil
}

func cmdFirmware(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("firmware", flag.ExitOnError)
	cacheDir := fs.String("cache", defaultCacheDir(), "Directory for cached stock and generated firmware")
	archiveDir := fs.String("archive-dir", "firmware", "Directory for local Git-LFS firmware archive")
	model := fs.String("model", "WBS13", "Scale model to generate (WBS02, WBS03, WBS04, WBS05, WBS06, WBS13)")
	syncAll := fs.Bool("sync-all", false, "Download, verify, and patch all 6 supported models into --archive-dir")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *syncAll {
		entries, err := firmware.SyncArchive(ctx, *archiveDir, func(stage string) {
			fmt.Println(" ", stage)
		})
		if err != nil {
			return err
		}
		fmt.Printf("\nArchived and verified %d scale firmware pairs in %s/:\n", len(entries), *archiveDir)
		for _, e := range entries {
			fmt.Printf("  %-5s  stock v%-4d -> YOW v%-4d  (%s)\n", e.Model, e.StockVersion, e.PatchedVersion, e.PatchedSHA256[:16])
		}
		return nil
	}

	_, meta, outPath, err := firmware.GenerateModel(ctx, *model, *archiveDir, *cacheDir, func(stage string) {
		fmt.Println(" ", stage)
	})
	if err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Patched Firmware Ready:")
	fmt.Printf("  File:           %s\n", outPath)
	fmt.Printf("  Model:          %s\n", meta.Model)
	fmt.Printf("  Version:        %d (%s)\n", meta.Version, meta.Classification)
	fmt.Printf("  Size:           %d bytes\n", meta.Size)
	fmt.Printf("  SHA-256:        %s\n", meta.SHA256)
	return nil
}

func cmdFlash(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("flash", flag.ExitOnError)
	deviceID := fs.String("device", "", "Optional BLE device address/UUID filter")
	timeout := fs.Duration("timeout", 20*time.Second, "BLE scan timeout")
	cacheDir := fs.String("cache", defaultCacheDir(), "Directory for cached stock and generated firmware")
	yes := fs.Bool("yes", false, "Skip interactive FLASH confirmation prompt")
	if err := fs.Parse(args); err != nil {
		return err
	}

	fmt.Println("Step 1/3: Preparing verified WBS13 YOW v103 firmware...")
	image, meta, outPath, err := firmware.Generate(ctx, *cacheDir, func(stage string) {
		fmt.Println(" ", stage)
	})
	if err != nil {
		return err
	}
	fmt.Printf("  Ready: %s (%d bytes, sha256=%s...)\n\n", outPath, len(image), meta.SHA256[:16])

	fmt.Println("Step 2/3: Connecting to your Body Smart (WBS13) over BLE...")
	adapter, err := ble.New()
	if err != nil {
		return err
	}
	session, id, err := connectAndProbe(ctx, adapter, *deviceID, *timeout)
	if err != nil {
		return err
	}
	defer session.Close()

	printIdentity(id, false)
	if !id.SupportedWBS13 {
		return errors.New("connected scale does not match verified WBS13 (Body Smart, bootloader 2)")
	}
	if id.FirmwareVersion == meta.Version {
		fmt.Printf("\nScale is already running YOW firmware v%d. Nothing to flash!\n", meta.Version)
		return nil
	}

	if !*yes {
		fmt.Printf("\nReady to flash %s (%d -> %d, %d bytes) to MAC %s.\n",
			meta.ReleaseID, id.FirmwareVersion, meta.Version, len(image), formatMAC(id.MAC))
		fmt.Println("Keep the scale powered and within Bluetooth range during transfer (~3–6 minutes).")
		fmt.Print("Type FLASH to proceed: ")
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		if strings.TrimSpace(line) != "FLASH" {
			return errors.New("aborted: confirmation did not match FLASH")
		}
	}

	fmt.Println("\nStep 3/3: Flashing firmware over BLE OTA (do not interrupt or remove batteries)...")
	// Defer Ctrl-C during OTA so we don't accidentally half-flash.
	otaCtx := context.Background()
	startTime := time.Now()
	lastPrint := time.Time{}
	err = session.InstallFirmware(otaCtx, image, func(stage string, sent, total int) {
		now := time.Now()
		if stage == "starting" {
			fmt.Println("  Erasing target flash bank on scale...")
			return
		}
		if stage == "complete" || now.Sub(lastPrint) >= 1*time.Second || sent == total {
			lastPrint = now
			pct := float64(sent) * 100 / float64(total)
			elapsed := now.Sub(startTime).Seconds()
			rate := 0.0
			eta := "--"
			if elapsed > 0.5 && sent > 0 {
				rate = float64(sent) / elapsed / 1024.0
				remSec := float64(total-sent) / (float64(sent) / elapsed)
				eta = (time.Duration(remSec) * time.Second).Round(time.Second).String()
			}
			fmt.Printf("\r  %-14s %7d / %d bytes (%5.1f%%)  %.1f KB/s  ETA %s   ", stage, sent, total, pct, rate, eta)
		}
	})
	fmt.Println()
	if err != nil {
		return err
	}

	fmt.Println("\nOTA transfer complete! Waiting for scale to finish post-OTA delay and soft-reboot...")
	fmt.Println("(Do NOT remove the batteries — WBS13 stores the explicit-slot boot flag in RTC backup RAM across soft-reboot.)")
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelWait()
	if err := session.WaitDisconnect(waitCtx); err == nil {
		fmt.Println("  Scale disconnected to reboot and install YOW v103!")
	} else {
		fmt.Println("  Timed out waiting for automatic disconnect; keeping connection quiet before closing.")
	}

	fmt.Println("\nWait ~30 seconds for the scale to finish installing v103 and boot (it will display a smiley face).")
	fmt.Println("Then put the scale back into setup mode (hold back button ~3s) and run:")
	fmt.Println("  sudo ./bin/anvil-cli probe --show-secret")
	fmt.Println("  sudo ./bin/anvil-cli setup --host YOUR_TRUENAS_HOST --transport http --ssid YOUR_WIFI --password YOUR_WIFI_PASS --complete")
	return nil
}

func cmdSetup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	deviceID := fs.String("device", "", "Optional BLE device address/UUID filter")
	timeout := fs.Duration("timeout", 20*time.Second, "BLE scan timeout")
	host := fs.String("host", "", "Owner server hostname or LAN IPv4 (max 48 chars, no scheme/port)")
	transport := fs.String("transport", "http", "Scale sync transport: http (port 80) or https (port 443)")
	ssid := fs.String("ssid", "", "Wi-Fi SSID to configure on the scale")
	password := fs.String("password", "", "Wi-Fi WPA2 password")
	zoneName := fs.String("tz", localTimeZone(), "IANA time zone for scale clock (e.g. America/Los_Angeles)")
	skipTime := fs.Bool("skip-time", false, "Skip setting scale clock/timezone")
	complete := fs.Bool("complete", false, "Send Complete Setup command so scale exits setup mode")
	enrollURL := fs.String("enroll-url", "", "Optional anvil-server base URL to auto-register this scale (e.g. http://192.168.1.50:8080)")
	adminPass := fs.String("admin-password", "", "Admin password for --enroll-url")
	scaleLabel := fs.String("label", "Body Smart", "Display label when auto-enrolling")
	if err := fs.Parse(args); err != nil {
		return err
	}

	adapter, err := ble.New()
	if err != nil {
		return err
	}
	session, id, err := connectAndProbe(ctx, adapter, *deviceID, *timeout)
	if err != nil {
		return err
	}
	defer session.Close()

	printIdentity(id, true)
	if !id.SupportedWBS13 || !id.OwnerFirmware {
		return errors.New("scale must be running YOW firmware (v100–v103) before running setup; run 'anvil-cli flash' first")
	}

	if *host != "" {
		fmt.Printf("\nSetting owner server to %s://%s...\n", *transport, *host)
		target, err := session.SetServer(ctx, *host, *transport)
		if err != nil {
			return err
		}
		fmt.Printf("  Verified on scale: %s://%s\n", target.Transport, target.Host)
	}

	if *ssid != "" {
		if *password == "" {
			return errors.New("--password is required when --ssid is provided")
		}
		fmt.Printf("\nConfiguring Wi-Fi network %q (scale will test connection)...\n", *ssid)
		res, err := session.ConnectWiFi(ctx, *ssid, *password)
		if err != nil {
			return err
		}
		fmt.Printf("  Stored SSID: %q | Join status: %v | Raw result (0x0106): %x\n", res.StoredSSID, res.Joined, res.RawStatus)
		if !res.Joined {
			fmt.Println("  Warning: scale reported Wi-Fi join failure. Verify your 2.4 GHz SSID/password (WPA2) and that your server is reachable.")
		}
	}

	if !*skipTime {
		now := time.Now()
		trip, err := tz.Compute(*zoneName, now)
		if err != nil {
			return err
		}
		fmt.Printf("\nSyncing scale clock (%s: offset=%ds, nextDST=%d, nextOffset=%ds)...\n", *zoneName, trip.Goff, trip.DST, trip.NGoff)
		if err := session.SetTime(ctx, uint32(now.Unix()), trip.Goff, trip.DST, trip.NGoff); err != nil {
			return err
		}
		fmt.Println("  Clock updated.")
	}

	if *enrollURL != "" {
		if id.Secret == "" {
			return errors.New("cannot auto-enroll: scale did not return a device secret")
		}
		fmt.Printf("\nRegistering scale %s with %s...\n", formatMAC(id.MAC), *enrollURL)
		if err := enrollScale(ctx, *enrollURL, *adminPass, *scaleLabel, id, *zoneName); err != nil {
			return err
		}
		fmt.Println("  Scale registered on anvil-server!")
	}

	if *complete {
		fmt.Println("\nSending Complete Setup command (scale will exit setup mode and disconnect)...")
		if err := session.CompleteSetup(ctx); err != nil {
			return err
		}
		fmt.Println("  Setup complete! Step on the scale to test your first Wi-Fi weigh-in.")
	}

	return nil
}

func cmdWizard(ctx context.Context, args []string) error {
	reader := bufio.NewReader(os.Stdin)
	prompt := func(label, def string) string {
		if def != "" {
			fmt.Printf("%s [%s]: ", label, def)
		} else {
			fmt.Printf("%s: ", label)
		}
		line, _ := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			return def
		}
		return line
	}

	fmt.Println("=== Anvil WBS13 Interactive Setup Wizard ===")
	fmt.Println("Put your Body Smart (WBS13) into Bluetooth setup mode (hold back button ~3 seconds).")
	prompt("Press Enter when ready to scan", "")

	adapter, err := ble.New()
	if err != nil {
		return err
	}
	session, id, err := connectAndProbe(ctx, adapter, "", 25*time.Second)
	if err != nil {
		return err
	}
	printIdentity(id, true)
	if !id.SupportedWBS13 {
		_ = session.Close()
		return errors.New("unsupported scale model or bootloader")
	}

	if !id.OwnerFirmware {
		_ = session.Close()
		ans := prompt("Scale is on stock firmware. Flash YOW v103 now? (y/n)", "y")
		if strings.ToLower(ans) != "y" {
			return nil
		}
		if err := cmdFlash(ctx, nil); err != nil {
			return err
		}
		fmt.Println("\nAfter the scale reboots and shows a smiley face, put it into setup mode again.")
		prompt("Press Enter when ready to configure server & Wi-Fi", "")
		session, id, err = connectAndProbe(ctx, adapter, "", 25*time.Second)
		if err != nil {
			return err
		}
		printIdentity(id, true)
	}
	defer session.Close()

	host := prompt("Your anvil-server hostname or TrueNAS LAN IPv4 (no http:// or port)", "")
	transport := prompt("Protocol (http for port 80, https for port 443)", "http")
	ssid := prompt("2.4 GHz Wi-Fi SSID (leave blank to skip)", "")
	pass := ""
	if ssid != "" {
		pass = prompt("Wi-Fi WPA2 password", "")
	}
	zone := prompt("IANA Time Zone", localTimeZone())

	if host != "" {
		target, err := session.SetServer(ctx, host, transport)
		if err != nil {
			return err
		}
		fmt.Printf("Saved server: %s://%s\n", target.Transport, target.Host)
	}
	if ssid != "" {
		res, err := session.ConnectWiFi(ctx, ssid, pass)
		if err != nil {
			return err
		}
		fmt.Printf("Wi-Fi stored=%q joined=%v raw=%x\n", res.StoredSSID, res.Joined, res.RawStatus)
	}
	trip, err := tz.Compute(zone, time.Now())
	if err == nil {
		_ = session.SetTime(ctx, uint32(time.Now().Unix()), trip.Goff, trip.DST, trip.NGoff)
	}
	if strings.ToLower(prompt("Send Complete Setup now? (y/n)", "y")) == "y" {
		if err := session.CompleteSetup(ctx); err != nil {
			return err
		}
	}

	fmt.Println("\n=== Done! Save these values in your anvil-server Web UI ===")
	fmt.Printf("  MAC:    %s\n", formatMAC(id.MAC))
	fmt.Printf("  Secret: %s\n", id.Secret)
	return nil
}

func localTimeZone() string {
	if z := os.Getenv("TZ"); z != "" {
		return z
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if idx := strings.Index(target, "zoneinfo/"); idx >= 0 {
			return target[idx+len("zoneinfo/"):]
		}
	}
	return "UTC"
}

func enrollScale(ctx context.Context, baseURL, adminPassword, label string, id *wpp.Identity, zoneName string) error {
	payload := map[string]any{
		"label":              label,
		"model":              "WBS13",
		"mac":                id.MAC,
		"secret":             id.Secret,
		"firmware_version":   id.FirmwareVersion,
		"bootloader_version": id.BootloaderVersion,
		"time_zone":          zoneName,
	}
	body, _ := json.Marshal(payload)
	endpoint := strings.TrimRight(baseURL, "/") + "/api/admin/scales"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if adminPassword != "" {
		req.SetBasicAuth("admin", adminPassword)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func cmdShortcut(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("shortcut", flag.ExitOnError)
	serverURL := fs.String("url", "http://YOUR-TRUENAS-IP:8080", "Anvil server URL (no trailing slash)")
	user := fs.String("user", "IAN", "3-letter user tag or numeric user ID")
	password := fs.String("password", "ENTER_API_PASSWORD", "Anvil Sync/Admin API password (leave placeholder to edit in Shortcuts)")
	since := fs.String("since", "2026-01-01", "Sync readings on or after YYYY-MM-DD")
	out := fs.String("out", filepath.Join("connectors", "apple-health", "Anvil Health Sync.shortcut"), "Output file path")
	unsigned := fs.Bool("unsigned", false, "Write unsigned XML plist without invoking macOS 'shortcuts sign'")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg := shortcut.Config{
		ServerURL: *serverURL,
		User:      *user,
		Password:  *password,
		Since:     *since,
	}

	if *unsigned {
		if err := shortcut.WriteUnsigned(cfg, *out); err != nil {
			return err
		}
		fmt.Printf("Built unsigned shortcut plist: %s\n", *out)
		return nil
	}

	if err := shortcut.WriteSigned(ctx, cfg, *out); err != nil {
		return err
	}
	fmt.Printf("Built signed shortcut: %s\n", *out)
	return nil
}

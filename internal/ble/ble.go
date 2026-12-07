// Package ble implements the Bluetooth Low Energy transport for Withings WBS13
// scales using tinygo.org/x/bluetooth (CoreBluetooth on macOS, BlueZ on Linux).
package ble

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ianmarmour/anvil/internal/wpp"
	"tinygo.org/x/bluetooth"
)

var (
	wbs13ServiceUUID = mustParseUUID(wpp.WBS13ServiceUUID)
	wbs13CharUUID    = mustParseUUID(wpp.WBS13CharacteristicUUID)
)

func mustParseUUID(s string) bluetooth.UUID {
	u, err := bluetooth.ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return u
}

// Device summarizes a Withings scale seen during a BLE scan.
type Device struct {
	Address    bluetooth.Address
	AddressStr string
	Name       string
	RSSI       int16
	HasWBS13   bool
}

// Adapter wraps the host Bluetooth LE adapter.
type Adapter struct {
	raw     *bluetooth.Adapter
	enabled bool
	mu      sync.Mutex

	disconnectMu sync.Mutex
	onDisconnect map[string]func(error)
}

// New enables and returns the default host BLE adapter.
func New() (*Adapter, error) {
	raw := bluetooth.DefaultAdapter
	if err := raw.Enable(); err != nil {
		return nil, fmt.Errorf("enable Bluetooth adapter: %w (check macOS Bluetooth privacy permissions for your terminal)", err)
	}
	a := &Adapter{
		raw:          raw,
		enabled:      true,
		onDisconnect: make(map[string]func(error)),
	}
	raw.SetConnectHandler(func(device bluetooth.Device, connected bool) {
		if connected {
			return
		}
		a.disconnectMu.Lock()
		cb := a.onDisconnect[device.Address.String()]
		a.disconnectMu.Unlock()
		if cb != nil {
			cb(errors.New("scale disconnected"))
		}
	})
	return a, nil
}

func isScaleCandidate(res bluetooth.ScanResult) (ok bool, hasWBS13 bool) {
	hasWBS13 = res.HasServiceUUID(wbs13ServiceUUID)
	name := strings.ToLower(strings.TrimSpace(res.LocalName()))
	if hasWBS13 || strings.HasPrefix(name, "body") || strings.Contains(name, "withings") {
		return true, hasWBS13
	}
	return false, false
}

// Scan discovers Withings scales over BLE until the timeout or context expires.
func (a *Adapter) Scan(ctx context.Context, timeout time.Duration, onFound func(Device)) ([]Device, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	foundMap := make(map[string]Device)
	var foundMu sync.Mutex

	scanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		err := a.raw.Scan(func(ad *bluetooth.Adapter, res bluetooth.ScanResult) {
			ok, hasWBS13 := isScaleCandidate(res)
			if !ok {
				return
			}
			addrStr := res.Address.String()
			name := strings.TrimSpace(res.LocalName())
			if name == "" {
				name = "Withings Scale"
			}
			dev := Device{
				Address:    res.Address,
				AddressStr: addrStr,
				Name:       name,
				RSSI:       res.RSSI,
				HasWBS13:   hasWBS13,
			}
			foundMu.Lock()
			_, existed := foundMap[addrStr]
			foundMap[addrStr] = dev
			foundMu.Unlock()
			if !existed && onFound != nil {
				onFound(dev)
			}
		})
		done <- err
	}()

	select {
	case <-scanCtx.Done():
		_ = a.raw.StopScan()
		<-done
	case err := <-done:
		if err != nil {
			return nil, fmt.Errorf("BLE scan failed: %w", err)
		}
	}

	foundMu.Lock()
	defer foundMu.Unlock()
	out := make([]Device, 0, len(foundMap))
	for _, d := range foundMap {
		out = append(out, d)
	}
	return out, nil
}

// ScanFirst finds the first matching WBS13 scale (or matching addressFilter) and stops immediately.
func (a *Adapter) ScanFirst(ctx context.Context, timeout time.Duration, addressFilter string) (*Device, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	filter := strings.ToLower(strings.TrimSpace(addressFilter))
	var chosen *Device
	var chosenMu sync.Mutex

	scanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		err := a.raw.Scan(func(ad *bluetooth.Adapter, res bluetooth.ScanResult) {
			ok, hasWBS13 := isScaleCandidate(res)
			if !ok {
				return
			}
			addrStr := res.Address.String()
			if filter != "" && strings.ToLower(addrStr) != filter {
				return
			}
			name := strings.TrimSpace(res.LocalName())
			if name == "" {
				name = "Withings Scale"
			}
			chosenMu.Lock()
			if chosen == nil {
				chosen = &Device{
					Address:    res.Address,
					AddressStr: addrStr,
					Name:       name,
					RSSI:       res.RSSI,
					HasWBS13:   hasWBS13,
				}
				chosenMu.Unlock()
				_ = ad.StopScan()
				return
			}
			chosenMu.Unlock()
		})
		done <- err
	}()

	select {
	case <-scanCtx.Done():
		_ = a.raw.StopScan()
		<-done
	case err := <-done:
		if err != nil {
			return nil, fmt.Errorf("BLE scan failed: %w", err)
		}
	}

	chosenMu.Lock()
	defer chosenMu.Unlock()
	if chosen == nil {
		return nil, errors.New("no Body Smart (WBS13) scale found; press and hold the button on the back of the scale for 3 seconds to enter setup mode and try again")
	}
	return chosen, nil
}

// Transport implements wpp.Transport over a connected WBS13 BLE GATT characteristic.
type Transport struct {
	adapter  *Adapter
	device   bluetooth.Device
	char     bluetooth.DeviceCharacteristic
	maxWrite int
	addrStr  string
}

// Connect connects to a discovered device, locates the WBS13 WPP service and
// characteristic, enables notifications (triggering OS pairing if needed), and
// returns a ready wpp.Session.
func (a *Adapter) Connect(ctx context.Context, dev Device, statusFn func(string)) (*wpp.Session, error) {
	if statusFn == nil {
		statusFn = func(string) {}
	}
	statusFn(fmt.Sprintf("Connecting to %s (%s)...", dev.Name, dev.AddressStr))
	device, err := a.raw.Connect(dev.Address, bluetooth.ConnectionParams{})
	if err != nil {
		return nil, fmt.Errorf("BLE connect failed: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = device.Disconnect()
		}
	}()

	statusFn("Discovering WBS13 WPP GATT service...")
	services, err := device.DiscoverServices([]bluetooth.UUID{wbs13ServiceUUID})
	if err != nil || len(services) == 0 {
		return nil, fmt.Errorf("WBS13 service %s not found on device: %w", wpp.WBS13ServiceUUID, err)
	}

	chars, err := services[0].DiscoverCharacteristics([]bluetooth.UUID{wbs13CharUUID})
	if err != nil || len(chars) == 0 {
		return nil, fmt.Errorf("WBS13 characteristic %s not found: %w", wpp.WBS13CharacteristicUUID, err)
	}
	char := chars[0]

	maxWrite := 20
	if mtu, err := char.GetMTU(); err == nil && mtu >= 20 {
		maxWrite = int(mtu)
		if maxWrite > 512 {
			maxWrite = 512
		}
	}

	tr := &Transport{
		adapter:  a,
		device:   device,
		char:     char,
		maxWrite: maxWrite,
		addrStr:  dev.AddressStr,
	}
	session := wpp.New(tr)

	a.disconnectMu.Lock()
	a.onDisconnect[dev.AddressStr] = session.Disconnected
	a.disconnectMu.Unlock()

	statusFn("Enabling WPP notifications (accept macOS Bluetooth pairing prompt if shown)...")
	notifyFn := func(buf []byte) {
		cp := make([]byte, len(buf))
		copy(cp, buf)
		session.Receive(cp)
	}
	if err := char.EnableNotifications(notifyFn); err != nil {
		// On first-time macOS pairing, the user dialog can exceed the library's 10s timeout.
		// Retry once after a brief pause if the context is still alive.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		if retryErr := char.EnableNotifications(notifyFn); retryErr != nil {
			return nil, fmt.Errorf("enable notifications failed (ensure Bluetooth pairing succeeded): %w", retryErr)
		}
	}

	// Re-read MTU after pairing/notifications in case link MTU was negotiated up.
	if mtu, err := char.GetMTU(); err == nil && int(mtu) > tr.maxWrite {
		tr.maxWrite = int(mtu)
		if tr.maxWrite > 512 {
			tr.maxWrite = 512
		}
	}

	cleanup = false
	return session, nil
}

func (t *Transport) Write(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := t.char.Write(data)
	return err
}

func (t *Transport) MaxWrite() int {
	return t.maxWrite
}

func (t *Transport) Close() error {
	t.adapter.disconnectMu.Lock()
	delete(t.adapter.onDisconnect, t.addrStr)
	t.adapter.disconnectMu.Unlock()
	if connected, err := t.device.Connected(); err == nil && connected {
		_ = t.char.EnableNotifications(nil)
		return t.device.Disconnect()
	}
	return nil
}

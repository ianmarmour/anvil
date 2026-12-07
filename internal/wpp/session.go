package wpp

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	WBS13ServiceUUID        = "00000020-5749-5448-0010-000000000000"
	WBS13CharacteristicUUID = "00000024-5749-5448-0010-000000000000"

	WBS13Bootloader     uint32 = 2
	WBS13HardwareVer    uint32 = 0xFFFFFF
	WBS13HostnameLimit         = 48
	WBS13StockVersion   uint32 = 1311
	WBS13OTABatchWindow        = 15
)

var (
	reHexMAC    = regexp.MustCompile(`^[0-9A-F]{12}$`)
	reHexSecret = regexp.MustCompile(`^[0-9a-fA-F]{16}$`)
	reHostLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	reIPv4Like  = regexp.MustCompile(`^\d+(?:\.\d+){3}$`)
)

// Transport abstracts the BLE GATT characteristic transport so the WBS13
// session state machine can be unit tested completely offline.
type Transport interface {
	Write(ctx context.Context, data []byte) error
	MaxWrite() int
	Close() error
}

type inboxItem struct {
	frame Frame
	err   error
}

// Session manages a WPP conversation with a WBS13 (Body Smart) scale.
type Session struct {
	transport Transport
	decoder   Decoder
	inbox     chan inboxItem
	mu        sync.Mutex
	closed    bool

	Identity *Identity
	MTU      int
}

// New wraps a connected BLE transport in a WBS13 WPP session.
func New(t Transport) *Session {
	return &Session{
		transport: t,
		inbox:     make(chan inboxItem, 64),
		MTU:       20,
	}
}

// Receive feeds raw notification bytes from the BLE characteristic into the session.
func (s *Session) Receive(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	frames, err := s.decoder.Feed(data)
	if err != nil {
		s.push(inboxItem{err: err})
		return
	}
	for _, f := range frames {
		s.push(inboxItem{frame: f})
	}
}

// Disconnected signals that the underlying BLE link dropped.
func (s *Session) Disconnected(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if err == nil {
		err = errors.New("scale disconnected")
	}
	s.push(inboxItem{err: err})
}

func (s *Session) push(item inboxItem) {
	select {
	case s.inbox <- item:
	default:
	}
}

// WaitDisconnect blocks until the scale drops the BLE link (for example during
// an automatic post-OTA reboot) or ctx expires.
func (s *Session) WaitDisconnect(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case item := <-s.inbox:
			if item.err != nil {
				return nil
			}
		}
	}
}

func (s *Session) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.transport.Close()
}

func (s *Session) sendRaw(ctx context.Context, data []byte) error {
	if len(data) > s.transport.MaxWrite() {
		return fmt.Errorf("packet size %d exceeds BLE write limit %d", len(data), s.transport.MaxWrite())
	}
	return s.transport.Write(ctx, data)
}

func (s *Session) waitFrame(ctx context.Context, command uint16, timeout time.Duration) (Frame, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return Frame{}, ctx.Err()
		case <-timer.C:
			return Frame{}, fmt.Errorf("timed out waiting for WPP command 0x%04x", command)
		case item := <-s.inbox:
			if item.err != nil {
				return Frame{}, item.err
			}
			f := item.frame
			if f.Command == CmdError {
				val, err := f.Value(TagError)
				if err != nil || len(val) != 6 {
					return Frame{}, errors.New("scale returned malformed WPP error")
				}
				rejected := binary.BigEndian.Uint16(val[0:2])
				code := int32(binary.BigEndian.Uint32(val[2:6]))
				return Frame{}, fmt.Errorf("scale rejected command 0x%04x with code %d", rejected, code)
			}
			if f.Command == command {
				return f, nil
			}
			if f.Command == CmdOTAStart || f.Command == CmdOTAProgress || f.Command == CmdOTAComplete {
				return Frame{}, fmt.Errorf("unexpected OTA frame 0x%04x while waiting for 0x%04x", f.Command, command)
			}
		}
	}
}

func (s *Session) request(ctx context.Context, command uint16, payload []byte, timeout time.Duration) (Frame, error) {
	pkt, err := EncodeFrame(command, payload)
	if err != nil {
		return Frame{}, err
	}
	if len(pkt) > s.MTU {
		return Frame{}, fmt.Errorf("control frame (%d bytes) exceeds negotiated MTU (%d bytes)", len(pkt), s.MTU)
	}
	if err := s.sendRaw(ctx, pkt); err != nil {
		return Frame{}, err
	}
	return s.waitFrame(ctx, command, timeout)
}

// Probe identifies the connected scale and negotiates the WBS13 BLE MTU.
func (s *Session) Probe(ctx context.Context) (*Identity, error) {
	s.Identity = nil
	s.MTU = 20

	reqPayload := EncodeTLV(TagProbeReq, []byte{0x01, 0x01, 0x00, 0x00, 0x00, 0x01})
	reply, err := s.request(ctx, CmdProbe, reqPayload, 20*time.Second)
	if err != nil {
		return nil, fmt.Errorf("identity probe: %w", err)
	}
	id, err := DecodeIdentity(reply)
	if err != nil {
		return nil, fmt.Errorf("decode probe: %w", err)
	}

	mac := strings.ToUpper(strings.NewReplacer(":", "", "-", "").Replace(id.MAC))
	if !reHexMAC.MatchString(mac) {
		return nil, fmt.Errorf("invalid MAC in probe: %q", id.MAC)
	}
	id.MAC = mac
	if id.Secret != "" && !reHexSecret.MatchString(id.Secret) {
		return nil, errors.New("malformed device secret in probe")
	}

	supported := id.Name == "Body Smart" &&
		id.BootloaderVersion == WBS13Bootloader &&
		id.HardwareVersion == WBS13HardwareVer
	id.Model = "WBS13"
	id.SupportedWBS13 = supported
	id.OwnerFirmware = isOwnerFirmware(id.FirmwareVersion)

	if supported {
		mtuReq := make([]byte, 2)
		binary.BigEndian.PutUint16(mtuReq, 512)
		mtuReply, err := s.request(ctx, CmdMTUExchange, EncodeTLV(TagMTUMaxPacket, mtuReq), 20*time.Second)
		if err != nil {
			return nil, fmt.Errorf("WBS13 MTU exchange: %w", err)
		}
		vMax, err := mtuReply.Value(TagMTUMaxPacket)
		if err != nil || len(vMax) != 2 {
			return nil, errors.New("invalid WBS13 MTU max packet response")
		}
		vAtt, err := mtuReply.Value(TagMTUAttPayload)
		if err != nil || len(vAtt) != 2 {
			return nil, errors.New("invalid WBS13 MTU ATT payload response")
		}
		h1 := int(binary.BigEndian.Uint16(vMax))
		h2 := int(binary.BigEndian.Uint16(vAtt))
		if h1 < 20 || h1 > 512 || h2 < 20 || h2 > 512 {
			return nil, fmt.Errorf("WBS13 MTU limits out of range: %d, %d", h1, h2)
		}
		s.MTU = minInt(h1, h2, s.transport.MaxWrite())
	}

	id.NegotiatedMTU = s.MTU
	s.Identity = id
	return id, nil
}

func isOwnerFirmware(v uint32) bool {
	return v >= 100 && v <= 103
}

func isKnownWBS13Firmware(v uint32) bool {
	return v == WBS13StockVersion || isOwnerFirmware(v)
}

func (s *Session) requireWBS13() error {
	if s.Identity == nil {
		return errors.New("probe must succeed before issuing commands")
	}
	if !s.Identity.SupportedWBS13 {
		return fmt.Errorf("connected device %q (bootloader=%d hw=0x%x) is not a supported WBS13 Body Smart",
			s.Identity.Name, s.Identity.BootloaderVersion, s.Identity.HardwareVersion)
	}
	return nil
}

// OwnerTarget holds the scale's configured custom server hostname and transport.
type OwnerTarget struct {
	Unset     bool   `json:"unset"`
	Host      string `json:"host,omitempty"`
	Transport string `json:"transport,omitempty"` // "http" | "https"
}

func (s *Session) ownerCmd(ctx context.Context, value []byte) ([]byte, error) {
	reply, err := s.request(ctx, CmdOwnerTarget, EncodeTLV(TagOwnerTarget, value), 20*time.Second)
	if err != nil {
		return nil, err
	}
	return reply.Value(TagOwnerTarget)
}

// ValidateHostname checks WBS13's 48-byte ASCII hostname/IPv4 constraints.
func ValidateHostname(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	if len(host) == 0 || len(host) > WBS13HostnameLimit {
		return "", fmt.Errorf("hostname must be 1–%d ASCII bytes", WBS13HostnameLimit)
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return "", errors.New("hostname must be ASCII")
		}
	}
	if reIPv4Like.MatchString(host) {
		if ip := net.ParseIP(host); ip == nil || ip.To4() == nil {
			return "", fmt.Errorf("invalid IPv4 address %q", host)
		}
	} else {
		for _, part := range strings.Split(host, ".") {
			if !reHostLabel.MatchString(part) {
				return "", errors.New("use a plain hostname or IPv4 address without scheme, port, or path")
			}
		}
	}
	if host == "withings.net" || strings.HasSuffix(host, ".withings.net") ||
		host == "withings.com" || strings.HasSuffix(host, ".withings.com") {
		return "", errors.New("hostname must point to your own server, not withings.net/com")
	}
	return host, nil
}

// Server reads the currently configured owner server via chunked 0x0170 op 5.
func (s *Session) Server(ctx context.Context) (*OwnerTarget, error) {
	if err := s.requireWBS13(); err != nil {
		return nil, err
	}
	if !s.Identity.OwnerFirmware {
		return nil, errors.New("reading owner server requires YOW firmware (v100–v103)")
	}
	var host []byte
	var expectedMode, expectedLen byte
	hasHeader := false
	for {
		data, err := s.ownerCmd(ctx, []byte{1, 5, byte(len(host))})
		if err != nil {
			return nil, err
		}
		if len(data) < 5 || data[0] != 1 || data[1] != 5 {
			return nil, errors.New("invalid owner target chunk response")
		}
		if data[2] == 2 && len(host) == 0 {
			return &OwnerTarget{Unset: true}, nil
		}
		chunkLen := len(data) - 5
		if data[2] != 0 || (data[3] != 0 && data[3] != 1) || data[4] < 1 || data[4] > 63 || chunkLen < 1 || chunkLen > 6 {
			return nil, fmt.Errorf("invalid owner target chunk (status=%d mode=%d total=%d chunk=%d)", data[2], data[3], data[4], chunkLen)
		}
		if hasHeader && (data[3] != expectedMode || data[4] != expectedLen) {
			return nil, errors.New("owner target changed mid-read")
		}
		expectedMode, expectedLen = data[3], data[4]
		hasHeader = true
		host = append(host, data[5:]...)
		if len(host) > int(expectedLen) {
			return nil, errors.New("owner target response exceeded declared length")
		}
		if len(host) == int(expectedLen) {
			tr := "http"
			if expectedMode == 1 {
				tr = "https"
			}
			return &OwnerTarget{
				Unset:     false,
				Host:      string(host),
				Transport: tr,
			}, nil
		}
	}
}

// SetServer stages, commits, and verifies an owner server target over BLE.
func (s *Session) SetServer(ctx context.Context, rawHost, transport string) (*OwnerTarget, error) {
	if err := s.requireWBS13(); err != nil {
		return nil, err
	}
	if !s.Identity.OwnerFirmware {
		return nil, errors.New("setting owner server requires YOW firmware (v100–v103)")
	}
	host, err := ValidateHostname(rawHost)
	if err != nil {
		return nil, err
	}
	var mode byte
	switch strings.ToLower(transport) {
	case "http":
		mode = 0
	case "https":
		mode = 1
	default:
		return nil, fmt.Errorf("unsupported transport %q (use http or https)", transport)
	}

	var rnd [1]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	transferID := (rnd[0] % 255) + 1
	raw := []byte(host)

	var cmds [][]byte
	cmds = append(cmds, []byte{1, 2, transferID, mode, byte(len(raw))})
	for off := 0; off < len(raw); off += 6 {
		end := off + 6
		if end > len(raw) {
			end = len(raw)
		}
		chunk := raw[off:end]
		c := make([]byte, 5+len(chunk))
		c[0], c[1], c[2], c[3], c[4] = 1, 3, transferID, byte(off), byte(len(chunk))
		copy(c[5:], chunk)
		cmds = append(cmds, c)
	}
	cmds = append(cmds, []byte{1, 4, transferID})

	for _, cmd := range cmds {
		reply, err := s.ownerCmd(ctx, cmd)
		if err != nil {
			return nil, fmt.Errorf("owner target op %d: %w", cmd[1], err)
		}
		expected := []byte{1, cmd[1], 0, mode, 0}
		if len(reply) != len(expected) {
			return nil, fmt.Errorf("owner target op %d rejected (reply=%x)", cmd[1], reply)
		}
		for i := range expected {
			if reply[i] != expected[i] {
				return nil, fmt.Errorf("owner target op %d rejected (reply=%x)", cmd[1], reply)
			}
		}
	}

	readback, err := s.Server(ctx)
	if err != nil {
		return nil, fmt.Errorf("verify server readback: %w", err)
	}
	if readback.Unset || readback.Host != host || readback.Transport != strings.ToLower(transport) {
		return nil, fmt.Errorf("server readback mismatch: got %+v", readback)
	}
	return readback, nil
}

// WiFi reads the stored Wi-Fi SSID (if any) from the WBS13.
func (s *Session) WiFi(ctx context.Context) (ssid string, unset bool, err error) {
	if err := s.requireWBS13(); err != nil {
		return "", false, err
	}
	if !s.Identity.OwnerFirmware {
		return "", false, errors.New("reading Wi-Fi requires YOW firmware (v100–v103)")
	}
	reply, err := s.request(ctx, CmdWifiRead, nil, 20*time.Second)
	if err != nil {
		return "", false, err
	}
	if len(reply.Payload) == 0 {
		return "", true, nil
	}
	data, err := reply.Value(TagWifiCreds)
	if err != nil {
		return "", false, err
	}
	if len(data) == 0 || len(data) < int(data[0])+2 {
		return "", false, errors.New("invalid stored Wi-Fi response")
	}
	end := int(data[0]) + 1
	passLen := int(data[end])
	if len(data) != end+1+passLen || passLen > 64 {
		return "", false, errors.New("invalid stored Wi-Fi password length")
	}
	return string(data[1:end]), false, nil
}

// WiFiResult holds the scale's response to a Wi-Fi connect/test request.
type WiFiResult struct {
	Joined     bool
	StoredSSID string
	RawStatus  []byte
}

// ConnectWiFi sends WPA2 Wi-Fi credentials to the scale and verifies join status.
func (s *Session) ConnectWiFi(ctx context.Context, ssid, password string) (*WiFiResult, error) {
	if err := s.requireWBS13(); err != nil {
		return nil, err
	}
	if !s.Identity.OwnerFirmware {
		return nil, errors.New("configuring Wi-Fi requires YOW firmware (v100–v103)")
	}
	if !isASCII(ssid) || !isASCII(password) || len(ssid) < 1 || len(ssid) > 32 || len(password) < 8 || len(password) > 63 {
		return nil, errors.New("SSID must be 1–32 ASCII bytes and WPA2 password 8–63 ASCII bytes")
	}

	credVal := make([]byte, 0, 2+len(ssid)+len(password))
	credVal = append(credVal, byte(len(ssid)))
	credVal = append(credVal, ssid...)
	credVal = append(credVal, byte(len(password)))
	credVal = append(credVal, password...)

	payload := append(EncodeTLV(TagWifiCreds, credVal), EncodeTLV(TagWifiFlag, nil)...)
	reply, err := s.request(ctx, CmdWifiConnect, payload, 90*time.Second)
	if err != nil {
		return nil, err
	}
	res, err := reply.Value(TagWifiResult)
	if err != nil || len(res) < 2 {
		return nil, errors.New("missing Wi-Fi connection result")
	}
	rawCopy := make([]byte, len(res))
	copy(rawCopy, res)
	joined := res[0] == 0 && res[1] == 0
	stored, _, err := s.WiFi(ctx)
	if err != nil {
		return &WiFiResult{Joined: joined, RawStatus: rawCopy}, err
	}
	return &WiFiResult{
		Joined:     joined,
		StoredSSID: stored,
		RawStatus:  rawCopy,
	}, nil
}

// SetTime configures the scale's UTC clock and timezone transition triplet.
func (s *Session) SetTime(ctx context.Context, utcSeconds uint32, goff int32, dst uint32, ngoff int32) error {
	if err := s.requireWBS13(); err != nil {
		return err
	}
	if !s.Identity.OwnerFirmware {
		return errors.New("setting clock requires YOW firmware (v100–v103)")
	}
	if abs32(goff) > 86400 || abs32(ngoff) > 86400 {
		return errors.New("invalid timezone offset")
	}
	val := make([]byte, 16)
	binary.BigEndian.PutUint32(val[0:4], utcSeconds)
	binary.BigEndian.PutUint32(val[4:8], uint32(goff))
	binary.BigEndian.PutUint32(val[8:12], dst)
	binary.BigEndian.PutUint32(val[12:16], uint32(ngoff))
	_, err := s.request(ctx, CmdSetTime, EncodeTLV(TagSetTime, val), 20*time.Second)
	return err
}

// CompleteSetup tells the scale to exit setup mode and begin normal Wi-Fi syncing.
func (s *Session) CompleteSetup(ctx context.Context) error {
	if err := s.requireWBS13(); err != nil {
		return err
	}
	if !s.Identity.OwnerFirmware {
		return errors.New("completing setup requires YOW firmware (v100–v103)")
	}
	_, err := s.request(ctx, CmdCompleteSetup, nil, 20*time.Second)
	return err
}

// InstallFirmware streams a validated WBS13 image over BLE using the 0x0401–0x0403 protocol.
func (s *Session) InstallFirmware(ctx context.Context, image []byte, progress func(stage string, sent, total int)) error {
	if progress == nil {
		progress = func(string, int, int) {}
	}
	if err := s.requireWBS13(); err != nil {
		return err
	}
	if !isKnownWBS13Firmware(s.Identity.FirmwareVersion) {
		return fmt.Errorf("unqualified source firmware version %d; refusing OTA", s.Identity.FirmwareVersion)
	}

	progress("starting", 0, len(image))
	startVal := make([]byte, 5)
	startVal[0] = 0
	binary.BigEndian.PutUint32(startVal[1:5], uint32(len(image)))
	reply, err := s.request(ctx, CmdOTAStart, EncodeTLV(TagOTAStart, startVal), 90*time.Second)
	if err != nil {
		return fmt.Errorf("OTA START failed: %w", err)
	}
	if len(reply.Payload) != 4 || reply.Payload[0] != 0 {
		return fmt.Errorf("OTA START rejected or malformed (payload=%x)", reply.Payload)
	}
	offered := int(binary.BigEndian.Uint16(reply.Payload[1:3]))
	batch := int(reply.Payload[3])
	if offered < 1 || offered > 512 || batch != WBS13OTABatchWindow {
		return fmt.Errorf("unexpected WBS13 OTA parameters: offered=%d batch=%d", offered, batch)
	}

	chunkSize := minInt(offered, s.transport.MaxWrite(), s.MTU)
	if chunkSize < 20 {
		return fmt.Errorf("BLE negotiated write size too small (%d bytes)", chunkSize)
	}

	sent := 0
	packets := 0
	for sent < len(image) {
		end := sent + chunkSize
		if end > len(image) {
			end = len(image)
		}
		if err := s.sendRaw(ctx, image[sent:end]); err != nil {
			return fmt.Errorf("OTA write at %d/%d: %w", sent, len(image), err)
		}
		sent = end
		packets++
		progress("transferring", sent, len(image))

		if packets%batch == 0 && sent < len(image) {
			ack, err := s.waitFrame(ctx, CmdOTAProgress, 60*time.Second)
			if err != nil {
				return fmt.Errorf("OTA ACK at %d/%d: %w", sent, len(image), err)
			}
			if len(ack.Payload) != 0 {
				return fmt.Errorf("unexpected OTA progress payload: %x", ack.Payload)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(30 * time.Millisecond):
			}
		}
	}

	// Wait for final 0x0403 COMPLETE (ignoring any final 0x0402 ACK first).
	timer := time.NewTimer(90 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errors.New("timed out waiting for OTA completion (0x0403)")
		case item := <-s.inbox:
			if item.err != nil {
				return item.err
			}
			if item.frame.Command == CmdOTAProgress && len(item.frame.Payload) == 0 {
				continue
			}
			if item.frame.Command != CmdOTAComplete || len(item.frame.Payload) != 0 {
				return fmt.Errorf("unexpected OTA completion frame 0x%04x (payload=%x)", item.frame.Command, item.frame.Payload)
			}
			progress("complete", sent, len(image))
			return nil
		}
	}
}

func minInt(a, b, c int) int {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

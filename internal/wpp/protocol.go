// Package wpp implements the Withings WPP/TLV binary framing and WBS13 scale
// provisioning, configuration, and OTA firmware update session state machine.
package wpp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"
)

const (
	MaxFramePayload = 8192

	CmdError         uint16 = 0x0100
	CmdProbe         uint16 = 0x0101
	CmdWifiConnect   uint16 = 0x0103
	CmdWifiRead      uint16 = 0x0104
	CmdCompleteSetup uint16 = 0x0113
	CmdMTUExchange   uint16 = 0x0155
	CmdOwnerTarget   uint16 = 0x0170
	CmdOTAStart      uint16 = 0x0401
	CmdOTAProgress   uint16 = 0x0402
	CmdOTAComplete   uint16 = 0x0403
	CmdSetTime       uint16 = 0x0501

	TagProbe         uint16 = 0x0101
	TagWifiCreds     uint16 = 0x0104
	TagWifiResult    uint16 = 0x0106
	TagError         uint16 = 0x0110
	TagWifiFlag      uint16 = 0x0113
	TagProbeReq      uint16 = 0x012A
	TagOwnerTarget   uint16 = 0x0170
	TagOTAStart      uint16 = 0x0401
	TagSetTime       uint16 = 0x0501
	TagMTUMaxPacket  uint16 = 0x0990
	TagMTUAttPayload uint16 = 0x0992
)

// TLV represents a single big-endian Type-Length-Value entry inside a WPP frame.
type TLV struct {
	Type  uint16
	Value []byte
}

// Frame represents a decoded WPP v1 frame.
type Frame struct {
	Command uint16
	Payload []byte
}

// EncodeTLV encodes a single TLV entry.
func EncodeTLV(kind uint16, value []byte) []byte {
	buf := make([]byte, 4+len(value))
	binary.BigEndian.PutUint16(buf[0:2], kind)
	binary.BigEndian.PutUint16(buf[2:4], uint16(len(value)))
	copy(buf[4:], value)
	return buf
}

// EncodeFrame wraps a command and payload in a WPP v1 header.
func EncodeFrame(command uint16, payload []byte) ([]byte, error) {
	if len(payload) > MaxFramePayload {
		return nil, fmt.Errorf("WPP frame payload too large (%d bytes)", len(payload))
	}
	buf := make([]byte, 5+len(payload))
	buf[0] = 1
	binary.BigEndian.PutUint16(buf[1:3], command)
	binary.BigEndian.PutUint16(buf[3:5], uint16(len(payload)))
	copy(buf[5:], payload)
	return buf, nil
}

// TLVs parses all TLV entries in the frame payload.
func (f Frame) TLVs() ([]TLV, error) {
	var out []TLV
	offset := 0
	for offset < len(f.Payload) {
		if offset+4 > len(f.Payload) {
			return nil, errors.New("truncated WPP TLV header")
		}
		kind := binary.BigEndian.Uint16(f.Payload[offset : offset+2])
		length := int(binary.BigEndian.Uint16(f.Payload[offset+2 : offset+4]))
		offset += 4
		if offset+length > len(f.Payload) {
			return nil, errors.New("truncated WPP TLV value")
		}
		val := make([]byte, length)
		copy(val, f.Payload[offset:offset+length])
		out = append(out, TLV{Type: kind, Value: val})
		offset += length
	}
	return out, nil
}

// Value returns the unique TLV value for the given tag, or an error if 0 or >1 exist.
func (f Frame) Value(kind uint16) ([]byte, error) {
	tlvs, err := f.TLVs()
	if err != nil {
		return nil, err
	}
	var match []byte
	count := 0
	for _, t := range tlvs {
		if t.Type == kind {
			match = t.Value
			count++
		}
	}
	if count != 1 {
		return nil, fmt.Errorf("expected one WPP TLV 0x%04x, found %d", kind, count)
	}
	return match, nil
}

// Decoder reassembles fragmented BLE notifications into WPP frames.
type Decoder struct {
	buf []byte
}

// Feed appends received bytes and returns any complete WPP frames.
func (d *Decoder) Feed(data []byte) ([]Frame, error) {
	d.buf = append(d.buf, data...)
	var frames []Frame
	for len(d.buf) >= 5 {
		version := d.buf[0]
		command := binary.BigEndian.Uint16(d.buf[1:3])
		length := int(binary.BigEndian.Uint16(d.buf[3:5]))
		if version != 1 || length > MaxFramePayload {
			d.buf = d.buf[:0]
			return nil, fmt.Errorf("invalid WPP frame header (version=%d length=%d)", version, length)
		}
		if len(d.buf) < 5+length {
			break
		}
		payload := make([]byte, length)
		copy(payload, d.buf[5:5+length])
		frames = append(frames, Frame{Command: command, Payload: payload})
		d.buf = d.buf[5+length:]
	}
	return frames, nil
}

// Identity contains the fields decoded from a WPP 0x0101 identity reply.
type Identity struct {
	Model             string `json:"model"`
	Name              string `json:"name"`
	MAC               string `json:"mac"`
	Secret            string `json:"secret,omitempty"`
	HardwareVersion   uint32 `json:"hardwareVersion"`
	Identifier        string `json:"identifier"`
	BootloaderVersion uint32 `json:"bootloaderVersion"`
	FirmwareVersion   uint32 `json:"firmwareVersion"`
	RescueVersion     uint32 `json:"rescueVersion"`
	NegotiatedMTU     int    `json:"negotiatedMtu"`
	SupportedWBS13    bool   `json:"supportedWbs13"`
	OwnerFirmware     bool   `json:"ownerFirmware"`
}

// DecodeIdentity decodes a 0x0101 probe response frame.
func DecodeIdentity(frame Frame) (*Identity, error) {
	data, err := frame.Value(TagProbe)
	if err != nil {
		return nil, err
	}
	if len(data) < 4 {
		return nil, errors.New("probe payload shorter than header")
	}
	offset := 4

	readText := func() (string, error) {
		if offset >= len(data) {
			return "", errors.New("truncated probe string length")
		}
		n := int(data[offset])
		offset++
		if offset+n > len(data) {
			return "", errors.New("truncated probe string bytes")
		}
		raw := data[offset : offset+n]
		offset += n
		if !utf8.Valid(raw) {
			return "", errors.New("invalid UTF-8 in probe string")
		}
		return string(raw), nil
	}

	readUint32 := func() (uint32, error) {
		if offset+4 > len(data) {
			return 0, errors.New("truncated probe uint32")
		}
		v := binary.BigEndian.Uint32(data[offset : offset+4])
		offset += 4
		return v, nil
	}

	name, err := readText()
	if err != nil {
		return nil, err
	}
	mac, err := readText()
	if err != nil {
		return nil, err
	}
	secret, err := readText()
	if err != nil {
		return nil, err
	}
	hwVer, err := readUint32()
	if err != nil {
		return nil, err
	}
	ident, err := readText()
	if err != nil {
		return nil, err
	}
	bootVer, err := readUint32()
	if err != nil {
		return nil, err
	}
	fwVer, err := readUint32()
	if err != nil {
		return nil, err
	}
	rescueVer, err := readUint32()
	if err != nil {
		return nil, err
	}
	if offset != len(data) {
		return nil, fmt.Errorf("unexpected %d trailing bytes in probe response", len(data)-offset)
	}

	return &Identity{
		Name:              name,
		MAC:               mac,
		Secret:            secret,
		HardwareVersion:   hwVer,
		Identifier:        ident,
		BootloaderVersion: bootVer,
		FirmwareVersion:   fwVer,
		RescueVersion:     rescueVer,
	}, nil
}

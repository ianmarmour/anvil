package wpp

import (
	"context"
	"encoding/binary"
	"testing"
)

type mockTransport struct {
	maxWrite int
	onWrite  func(data []byte)
}

func (m *mockTransport) Write(_ context.Context, data []byte) error {
	if m.onWrite != nil {
		cp := make([]byte, len(data))
		copy(cp, data)
		m.onWrite(cp)
	}
	return nil
}

func (m *mockTransport) MaxWrite() int { return m.maxWrite }
func (m *mockTransport) Close() error  { return nil }

func buildProbePayload(name, mac, secret string, hw uint32, ident string, boot, fw, rescue uint32) []byte {
	var b []byte
	b = append(b, 0, 0, 0, 0)
	addStr := func(s string) {
		b = append(b, byte(len(s)))
		b = append(b, s...)
	}
	addU32 := func(v uint32) {
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], v)
		b = append(b, tmp[:]...)
	}
	addStr(name)
	addStr(mac)
	addStr(secret)
	addU32(hw)
	addStr(ident)
	addU32(boot)
	addU32(fw)
	addU32(rescue)
	return EncodeTLV(TagProbe, b)
}

func TestFrameRoundTripAndFragmentation(t *testing.T) {
	pkt, err := EncodeFrame(CmdProbe, EncodeTLV(TagProbeReq, []byte{1, 2, 3, 4}))
	if err != nil {
		t.Fatalf("EncodeFrame: %v", err)
	}

	var dec Decoder
	var got []Frame
	for i := 0; i < len(pkt); i += 3 {
		end := i + 3
		if end > len(pkt) {
			end = len(pkt)
		}
		frames, err := dec.Feed(pkt[i:end])
		if err != nil {
			t.Fatalf("Feed: %v", err)
		}
		got = append(got, frames...)
	}
	if len(got) != 1 || got[0].Command != CmdProbe {
		t.Fatalf("unexpected decoded frames: %+v", got)
	}
	val, err := got[0].Value(TagProbeReq)
	if err != nil || string(val) != "\x01\x02\x03\x04" {
		t.Fatalf("unexpected TLV value: %x, %v", val, err)
	}
}

func TestWBS13ProbeAndOwnerTarget(t *testing.T) {
	var sess *Session
	var storedHost string
	var storedMode byte
	var staging []byte
	var stagingMode byte

	mt := &mockTransport{maxWrite: 185}
	mt.onWrite = func(data []byte) {
		var d Decoder
		frames, err := d.Feed(data)
		if err != nil || len(frames) != 1 {
			t.Fatalf("bad outbound frame: %v", err)
		}
		f := frames[0]
		switch f.Command {
		case CmdProbe:
			reply, _ := EncodeFrame(CmdProbe, buildProbePayload("Body Smart", "00:24:e4:aa:bb:cc", "0123456789abcdef", 0xFFFFFF, "wbs13", 2, 103, 0))
			sess.Receive(reply)
		case CmdMTUExchange:
			var p1, p2 [2]byte
			binary.BigEndian.PutUint16(p1[:], 256)
			binary.BigEndian.PutUint16(p2[:], 182)
			payload := append(EncodeTLV(TagMTUMaxPacket, p1[:]), EncodeTLV(TagMTUAttPayload, p2[:])...)
			reply, _ := EncodeFrame(CmdMTUExchange, payload)
			sess.Receive(reply)
		case CmdOwnerTarget:
			val, _ := f.Value(TagOwnerTarget)
			op := val[1]
			switch op {
			case 2: // Begin
				stagingMode = val[3]
				staging = make([]byte, val[4])
				reply, _ := EncodeFrame(CmdOwnerTarget, EncodeTLV(TagOwnerTarget, []byte{1, 2, 0, stagingMode, 0}))
				sess.Receive(reply)
			case 3: // Data
				off := int(val[3])
				n := int(val[4])
				copy(staging[off:off+n], val[5:5+n])
				reply, _ := EncodeFrame(CmdOwnerTarget, EncodeTLV(TagOwnerTarget, []byte{1, 3, 0, stagingMode, 0}))
				sess.Receive(reply)
			case 4: // Commit
				storedHost = string(staging)
				storedMode = stagingMode
				reply, _ := EncodeFrame(CmdOwnerTarget, EncodeTLV(TagOwnerTarget, []byte{1, 4, 0, stagingMode, 0}))
				sess.Receive(reply)
			case 5: // Get Chunk
				off := int(val[2])
				if storedHost == "" {
					reply, _ := EncodeFrame(CmdOwnerTarget, EncodeTLV(TagOwnerTarget, []byte{1, 5, 2, 0, 0}))
					sess.Receive(reply)
					return
				}
				end := off + 6
				if end > len(storedHost) {
					end = len(storedHost)
				}
				resp := append([]byte{1, 5, 0, storedMode, byte(len(storedHost))}, []byte(storedHost[off:end])...)
				reply, _ := EncodeFrame(CmdOwnerTarget, EncodeTLV(TagOwnerTarget, resp))
				sess.Receive(reply)
			}
		}
	}

	sess = New(mt)
	id, err := sess.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if !id.SupportedWBS13 || !id.OwnerFirmware || id.MAC != "0024E4AABBCC" || id.NegotiatedMTU != 182 {
		t.Fatalf("unexpected probe identity: %+v", id)
	}

	target, err := sess.SetServer(context.Background(), "scale.home.arpa", "https")
	if err != nil {
		t.Fatalf("SetServer failed: %v", err)
	}
	if target.Host != "scale.home.arpa" || target.Transport != "https" {
		t.Fatalf("unexpected readback: %+v", target)
	}
}

func TestValidateHostname(t *testing.T) {
	if got, err := ValidateHostname("192.168.1.50"); err != nil || got != "192.168.1.50" {
		t.Fatalf("expected valid IPv4, got %q %v", got, err)
	}
	if _, err := ValidateHostname("wbs13-ws.withings.net"); err == nil {
		t.Fatal("expected withings.net to be rejected")
	}
	if _, err := ValidateHostname("http://192.168.1.50"); err == nil {
		t.Fatal("expected URL with scheme to be rejected")
	}
}

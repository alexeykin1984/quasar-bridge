package esphome

import (
	"bufio"
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

var testMAC = strings.ToUpper(net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}.String())

func startTest(t *testing.T) (*Server, net.Conn, *bufio.Reader) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	s := New(Config{Name: "qb-test", FriendlyName: "Тест", MAC: testMAC, Version: "0.7.6-assist", QuietSound: true, StatePath: filepath.Join(t.TempDir(), "s.json")}, false, true)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Serve(ctx, addr)
	var c net.Conn
	for i := 0; i < 50; i++ {
		if c, err = net.Dial("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return s, c, bufio.NewReader(c)
}

func expect(t *testing.T, r *bufio.Reader, c net.Conn, want uint64) []byte {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	typ, p, err := readFrame(r)
	if err != nil || typ != want {
		t.Fatalf("got type %d err %v, want %d", typ, err, want)
	}
	return p
}

func fields(p []byte) map[protowire.Number][]any {
	out := map[protowire.Number][]any{}
	for len(p) > 0 {
		num, typ, n := protowire.ConsumeTag(p)
		p = p[n:]
		switch typ {
		case protowire.BytesType:
			v, m := protowire.ConsumeString(p)
			out[num] = append(out[num], v)
			p = p[m:]
		case protowire.VarintType:
			v, m := protowire.ConsumeVarint(p)
			out[num] = append(out[num], v)
			p = p[m:]
		case protowire.Fixed32Type:
			v, m := protowire.ConsumeFixed32(p)
			out[num] = append(out[num], v)
			p = p[m:]
		}
	}
	return out
}

func TestHandshakeListSubscribeSwitchAndRecord(t *testing.T) {
	s, c, r := startTest(t)
	quiet := false
	s.OnQuiet = func(v bool) { quiet = v }
	c.Write(frame(msgHelloRequest, appendString(nil, 1, "aioesphomeapi")))
	if f := fields(expect(t, r, c, msgHelloResponse)); f[1][0] != uint64(1) || f[4][0] != "qb-test" {
		t.Fatalf("hello=%v", f)
	}
	c.Write(frame(msgDeviceInfoRequest, nil))
	if f := fields(expect(t, r, c, msgDeviceInfoResponse)); f[3][0] != testMAC || f[13][0] != "Тест" {
		t.Fatalf("info=%v", f)
	}
	c.Write(frame(msgListEntitiesRequest, nil))
	for _, want := range []uint64{msgListTextSensor, msgListTextSensor, msgListTextSensor, msgListTextSensor, msgListTextSensor, msgListTextSensor, msgListSensor, msgListEvent, msgListSwitch, msgListSwitch} {
		expect(t, r, c, want)
	}
	if f := fields(expect(t, r, c, msgListSelect)); f[2][0] != keyQuietSound || len(f[6]) != len(quietSoundOptions) {
		t.Fatalf("select entity=%v", f)
	}
	expect(t, r, c, msgListEntitiesDone)
	c.Write(frame(msgSubscribeStates, nil))
	for _, want := range []uint64{msgTextSensorState, msgTextSensorState, msgTextSensorState, msgTextSensorState, msgTextSensorState, msgTextSensorState, msgSwitchState, msgSwitchState, msgSensorState} {
		expect(t, r, c, want)
	}
	if f := fields(expect(t, r, c, msgSelectState)); f[2][0] != defaultQuietSoundOption {
		t.Fatalf("initial select state=%v", f)
	}
	c.Write(frame(msgPingRequest, nil))
	expect(t, r, c, msgPingResponse)

	cmd := appendBool(appendFixed(nil, 1, keyQuiet), 2, true)
	c.Write(frame(msgSwitchCommand, cmd))
	if f := fields(expect(t, r, c, msgSwitchState)); f[1][0] != keyQuiet || f[2][0] != uint64(1) {
		t.Fatalf("switch state=%v", f)
	}
	if !quiet || !s.Quiet() {
		t.Fatal("quiet switch not applied")
	}
	c.Write(frame(msgSelectCommand, appendString(appendFixed(nil, 1, keyQuietSound), 2, "Колокольчик")))
	if f := fields(expect(t, r, c, msgSelectState)); f[2][0] != "Колокольчик" {
		t.Fatalf("select state=%v", f)
	}
	c.Write(frame(msgSelectCommand, appendString(appendFixed(nil, 1, keyQuietSound), 2, "unknown")))
	c.Write(frame(msgPingRequest, nil))
	expect(t, r, c, msgPingResponse)

	again := New(Config{StatePath: s.cfg.StatePath}, false, false)
	if !again.Quiet() || !again.Home() || again.QuietSound() != "alice-sounds-things-bell-1.opus" {
		t.Fatal("switch state not persisted")
	}

	s.Record("включи свет", "home", "", false, 250*time.Millisecond)
	if f := fields(expect(t, r, c, msgTextSensorState)); f[2][0] != "включи свет" {
		t.Fatalf("phrase=%v", f)
	}
	expect(t, r, c, msgTextSensorState)
	if f := fields(expect(t, r, c, msgTextSensorState)); f[2][0] != "(звуковое подтверждение)" {
		t.Fatalf("answer=%v", f)
	}
	expect(t, r, c, msgSensorState)
	if f := fields(expect(t, r, c, msgEventResponse)); f[1][0] != keyCommand || f[2][0] != "home" {
		t.Fatalf("event=%v", f)
	}
	s.SetConnectivity("unreachable", "http_ok", "gigaam")
	if f := fields(expect(t, r, c, msgTextSensorState)); f[1][0] != keyYandexStatus || f[2][0] != "unreachable" {
		t.Fatalf("Yandex status=%v", f)
	}
	if f := fields(expect(t, r, c, msgTextSensorState)); f[1][0] != keyOfflineStatus || f[2][0] != "http_ok" {
		t.Fatalf("offline helper status=%v", f)
	}
	if f := fields(expect(t, r, c, msgTextSensorState)); f[1][0] != keyOfflineSTT || f[2][0] != "gigaam" {
		t.Fatalf("offline STT=%v", f)
	}
	s.SetConnectivity("unreachable", "http_ok", "gigaam")
	c.Write(frame(msgPingRequest, nil))
	expect(t, r, c, msgPingResponse)

	s.Record("какая погода", "yandex", "", false, 0)
	for i := 0; i < 3; i++ {
		expect(t, r, c, msgTextSensorState)
	}
	if f := fields(expect(t, r, c, msgSensorState)); f[1][0] != keyLatency || f[3][0] != uint64(1) {
		t.Fatalf("Yandex latency=%v", f)
	}
	expect(t, r, c, msgEventResponse)

	c.Write(frame(msgDisconnectRequest, nil))
	expect(t, r, c, msgDisconnectResponse)
}

func TestEncryptedClientRejected(t *testing.T) {
	_, c, r := startTest(t)
	c.Write([]byte{1, 0, 0})
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := r.ReadByte(); err == nil {
		t.Fatal("expected connection close")
	}
}

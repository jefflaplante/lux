package lux

import (
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// buildBroadcast builds a protocol=5 TranslatedData holding-register frame
// (Address=inverter, CRC valid) carrying the given datalog/inverter serials —
// mirroring the frames a dongle broadcasts on its own cadence. Serial fields
// are padded/truncated to 10 bytes exactly like real frames.
func buildBroadcast(datalog, inverter string, startReg uint16, values []uint16) []byte {
	valueLen := len(values) * 2
	// Total: header(2) + proto(2) + framelen(2) + unknown(1) + tcpfunc(1) +
	//        datalog(10) + datalen(2) + addr(1) + devfunc(1) + inverter(10) +
	//        startreg(2) + vlb(1) + values(N) + crc(2)
	total := 35 + valueLen + 2
	pkt := make([]byte, total)
	pkt[0], pkt[1] = Header[0], Header[1]
	binary.LittleEndian.PutUint16(pkt[2:4], 5)               // Protocol=5
	binary.LittleEndian.PutUint16(pkt[4:6], uint16(total-6)) // Frame length
	pkt[6] = 0x01                                            // Unknown
	pkt[7] = FuncTranslatedData
	dl := serialToBytes(datalog)
	copy(pkt[8:18], dl[:])
	binary.LittleEndian.PutUint16(pkt[18:20], uint16(total-20)) // Data length
	pkt[20] = 0x01                                              // Address=inverter
	pkt[21] = ModbusReadHolding
	iv := serialToBytes(inverter)
	copy(pkt[22:32], iv[:])
	binary.LittleEndian.PutUint16(pkt[32:34], startReg)
	pkt[34] = byte(valueLen) // VLB
	for i, v := range values {
		binary.LittleEndian.PutUint16(pkt[35+i*2:35+i*2+2], v)
	}
	crc := CRC16Modbus(pkt[20 : total-2])
	binary.LittleEndian.PutUint16(pkt[total-2:], crc)
	return pkt
}

// buildHeartbeat builds an 18-byte 0xC1 heartbeat frame. Heartbeats carry the
// datalog serial (bytes 8-18) but no inverter serial.
func buildHeartbeat(datalog string) []byte {
	pkt := make([]byte, 18)
	pkt[0], pkt[1] = Header[0], Header[1]
	binary.LittleEndian.PutUint16(pkt[2:4], 1)  // Protocol=1
	binary.LittleEndian.PutUint16(pkt[4:6], 12) // Frame length (18-6)
	pkt[6] = 0x01                               // Unknown
	pkt[7] = FuncHeartbeat
	dl := serialToBytes(datalog)
	copy(pkt[8:18], dl[:])
	return pkt
}

// startSerialServer accepts one TCP connection on a loopback listener and
// runs fn to serve it. Returns host and port for NewClient.
func startSerialServer(t *testing.T, fn func(conn net.Conn)) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		fn(conn)
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func TestConnectAutodetectsSerials(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		conn.Write(buildBroadcast("DL12345678", "INV8765432", 21, []uint16{0xABCD}))
	})
	c := NewClient(host, port, "", "")
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != "DL12345678" {
		t.Errorf("DatalogSerial = %q, want DL12345678", got)
	}
	if got := c.GetInverterSerial(); got != "INV8765432" {
		t.Errorf("InverterSerial = %q, want INV8765432", got)
	}
}

func TestConnectExplicitSerialsWin(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		conn.Write(buildBroadcast("DL12345678", "INV8765432", 21, []uint16{0xABCD}))
	})
	c := NewClient(host, port, "FLAGDATALOG", "FLAGINVERT1")
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != "FLAGDATALOG" {
		t.Errorf("DatalogSerial = %q, want explicit FLAGDATALOG to win", got)
	}
	if got := c.GetInverterSerial(); got != "FLAGINVERT1" {
		t.Errorf("InverterSerial = %q, want explicit FLAGINVERT1 to win", got)
	}
}

func TestConnectExplicitDatalogOnlyLearnsInverter(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		conn.Write(buildBroadcast("DL12345678", "INV8765432", 21, []uint16{0xABCD}))
	})
	c := NewClient(host, port, "FLAGDATALOG", "")
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != "FLAGDATALOG" {
		t.Errorf("DatalogSerial = %q, want explicit FLAGDATALOG to win", got)
	}
	if got := c.GetInverterSerial(); got != "INV8765432" {
		t.Errorf("InverterSerial = %q, want learned INV8765432", got)
	}
}

func TestConnectAutodetectIgnoresHeartbeatForInverter(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		conn.Write(buildHeartbeat("HBDATALOG1"))
		time.Sleep(300 * time.Millisecond) // keep conn open through detection
	})
	c := NewClient(host, port, "", "")
	c.detectTimeout = 100 * time.Millisecond
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != "HBDATALOG1" {
		t.Errorf("DatalogSerial = %q, want HBDATALOG1 from heartbeat", got)
	}
	if got := c.GetInverterSerial(); got != PlaceholderSerial {
		t.Errorf("InverterSerial = %q, want placeholder (heartbeats carry no inverter serial)", got)
	}
}

func TestConnectAutodetectRejectsBadCRCForInverter(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		bad := buildBroadcast("DL12345678", "INV8765432", 21, []uint16{0xABCD})
		bad[len(bad)-1] ^= 0xFF // corrupt CRC: inverter bytes are inside CRC scope
		conn.Write(bad)
		time.Sleep(300 * time.Millisecond)
	})
	c := NewClient(host, port, "", "")
	c.detectTimeout = 100 * time.Millisecond
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != "DL12345678" {
		t.Errorf("DatalogSerial = %q, want DL12345678 (header bytes are CRC-free)", got)
	}
	if got := c.GetInverterSerial(); got != PlaceholderSerial {
		t.Errorf("InverterSerial = %q, want placeholder (bad-CRC frame must not teach the inverter serial)", got)
	}
}

func TestConnectAutodetectTimeoutFallsBackToPlaceholder(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		time.Sleep(500 * time.Millisecond) // silence: no frames during detection
	})
	c := NewClient(host, port, "", "")
	c.detectTimeout = 100 * time.Millisecond
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect must not fail on autodetect timeout, got: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != PlaceholderDatalog {
		t.Errorf("DatalogSerial = %q, want placeholder fallback %q", got, PlaceholderDatalog)
	}
	if got := c.GetInverterSerial(); got != PlaceholderSerial {
		t.Errorf("InverterSerial = %q, want placeholder fallback %q", got, PlaceholderSerial)
	}
}

func TestConnectAutodetectSendsNothing(t *testing.T) {
	// Detection must be listen-only: requests addressed to placeholder serials
	// are silently dropped by the dongle (bd-v1as), so Connect must not write
	// any probe bytes.
	sent := make(chan int, 1)
	host, port := startSerialServer(t, func(conn net.Conn) {
		conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		if err != nil {
			sent <- 0
			return
		}
		sent <- n
	})
	c := NewClient(host, port, "", "")
	c.detectTimeout = 100 * time.Millisecond
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if n := <-sent; n != 0 {
		t.Errorf("Connect sent %d bytes during serial detection, want 0 (listen-only)", n)
	}
}

func TestConnectAutodetectTrimsPaddedSerial(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		// Real frames pad serials to exactly 10 bytes; short serials arrive
		// space-padded and must be trimmed when learned.
		conn.Write(buildBroadcast("ABC123", "INV42", 21, []uint16{1}))
	})
	c := NewClient(host, port, "", "")
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != "ABC123" {
		t.Errorf("DatalogSerial = %q, want trimmed ABC123", got)
	}
	if got := c.GetInverterSerial(); got != "INV42" {
		t.Errorf("InverterSerial = %q, want trimmed INV42", got)
	}
}

func TestPlaceholderSerialConsts(t *testing.T) {
	// The placeholders are the historical cmd defaults; requests built with
	// them are what the dongle silently drops (bd-v1as), so they must stay
	// exactly these values.
	if PlaceholderDatalog != "AAAAAAAAAA" {
		t.Errorf("PlaceholderDatalog = %q, want AAAAAAAAAA", PlaceholderDatalog)
	}
	if PlaceholderSerial != "1234567890" {
		t.Errorf("PlaceholderSerial = %q, want 1234567890", PlaceholderSerial)
	}
}

func TestConnectExplicitSerialOnlyLearnsDatalog(t *testing.T) {
	host, port := startSerialServer(t, func(conn net.Conn) {
		conn.Write(buildBroadcast("DL12345678", "INV8765432", 21, []uint16{0xABCD}))
	})
	c := NewClient(host, port, "", "FLAGINVERT1")
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if got := c.GetDatalogSerial(); got != "DL12345678" {
		t.Errorf("DatalogSerial = %q, want learned DL12345678", got)
	}
	if got := c.GetInverterSerial(); got != "FLAGINVERT1" {
		t.Errorf("InverterSerial = %q, want explicit FLAGINVERT1 to win", got)
	}
}

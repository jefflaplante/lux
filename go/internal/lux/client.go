package lux

import (
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Client connects to a LuxPower WiFi dongle and provides
// read/write access to inverter registers.
type Client struct {
	host    string
	port    int
	conn    net.Conn
	mu      sync.Mutex
	datalog string
	serial  string

	// Write safety
	guard *WriteGuard

	// Unconsumed bytes from ReadHoldingRange (may hold a partial frame)
	rbuf []byte

	// Register data frames dropped for failing CRC
	badCRC atomic.Uint64

	// detectTimeout bounds the serial-autodetect read after dial.
	// Zero means the default (DetectTimeout). Test hook only.
	detectTimeout time.Duration

	// Latest register snapshots
	holdingMu sync.RWMutex
	holding   map[uint16]uint16

	inputMu sync.RWMutex
	input   map[uint16]uint16
}

// NewClient creates a new LuxPower client.
func NewClient(host string, port int, datalog, serial string) *Client {
	return &Client{
		host:    host,
		port:    port,
		datalog: datalog,
		serial:  serial,
		guard:   NewWriteGuard(),
		holding: make(map[uint16]uint16),
		input:   make(map[uint16]uint16),
	}
}

// Connect establishes a TCP connection to the dongle, then listens briefly
// for a broadcast frame to learn the real datalog/inverter serials (see
// detectSerials). It never fails because of detection: on timeout it falls
// back to the configured serials.
func (c *Client) Connect() error {
	addr := net.JoinHostPort(c.host, fmt.Sprintf("%d", c.port))
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", addr, err)
	}
	c.conn = conn
	c.detectSerials(conn)
	return nil
}

// detectSerials learns the datalog and inverter serials from the first
// broadcast frames the dongle sends: the datalog serial is header bytes 8-18
// of every frame, the inverter serial is bytes 22-32 of TranslatedData
// responses (inside the CRC scope, so only CRC-valid frames teach it).
//
// Detection is listen-only — no request bytes are written. Requests built
// with wrong serials are silently dropped by the dongle (bd-v1as), so
// probing with placeholder serials would be both useless and harmful.
//
// Explicitly configured serials are never overwritten. If no frame arrives
// within the timeout, a warning is logged and the configured/placeholder
// serials are kept; Connect still succeeds.
func (c *Client) detectSerials(conn net.Conn) {
	timeout := c.detectTimeout
	if timeout <= 0 {
		timeout = DetectTimeout
	}

	// Explicit config wins over what we might learn from the wire.
	learnDatalog := c.datalog == ""
	learnInverter := c.serial == ""
	if !learnDatalog && !learnInverter {
		return
	}

	var gotDatalog, gotInverter string
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)

	for (gotDatalog == "" || gotInverter == "") && time.Now().Before(deadline) {
		if err := conn.SetReadDeadline(deadline); err != nil {
			log.Printf("lux: serial detection aborted (read deadline: %v)", err)
			return
		}
		n, err := conn.Read(tmp)
		if err != nil {
			// Timeout is expected on an idle link; anything else is logged
			// but still non-fatal.
			if !isTimeoutErr(err) {
				log.Printf("lux: serial detection read error: %v", err)
			}
			break
		}
		buf = append(buf, tmp[:n]...)
		packets, consumed := FindPackets(buf)
		buf = buf[consumed:]
		for _, pkt := range packets {
			if s := trimSerial(pkt.Datalog); s != "" {
				gotDatalog = s
			}
			// Inverter bytes sit inside the CRC scope of TranslatedData
			// frames; only trust CRC-valid inverter-originated frames.
			if pkt.TCPFunction == FuncTranslatedData && pkt.Address == 1 && pkt.CRCValid {
				if s := trimSerial(pkt.Inverter); s != "" {
					gotInverter = s
				}
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if learnDatalog && gotDatalog != "" {
		c.datalog = gotDatalog
	}
	if learnInverter && gotInverter != "" {
		c.serial = gotInverter
	}
	if c.datalog == "" {
		c.datalog = PlaceholderDatalog
	}
	if c.serial == "" {
		c.serial = PlaceholderSerial
	}
	if (learnDatalog && gotDatalog == "") || (learnInverter && gotInverter == "") {
		log.Printf("lux: no serials detected within %v; using datalog=%s inverter=%s",
			timeout, c.datalog, c.serial)
	}
}

// trimSerial strips the space padding the protocol pads serials to exactly
// 10 bytes with, returning "" for all-padding (empty) fields.
func trimSerial(s string) string {
	return strings.TrimRight(s, " ")
}

// Close closes the connection.
func (c *Client) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// Listen reads packets from the dongle and updates internal register state.
// It blocks until the connection is closed or an error occurs.
// The callback is called for each decoded packet (can be nil).
func (c *Client) Listen(callback func(*Packet)) error {
	buf := make([]byte, 0, 8192)
	tmp := make([]byte, 4096)

	for {
		if err := c.conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return err
		}
		n, err := c.conn.Read(tmp)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		buf = append(buf, tmp[:n]...)

		packets, consumed := FindPackets(buf)
		if consumed > 0 {
			buf = buf[consumed:]
		}

		for _, pkt := range packets {
			if !c.accept(pkt) {
				continue
			}
			c.updateRegisters(pkt)
			if callback != nil {
				callback(pkt)
			}
		}
	}
}

// accept reports whether a decoded packet may update state. Register data
// frames that fail CRC are dropped (never stored or delivered) and counted.
func (c *Client) accept(pkt *Packet) bool {
	if (pkt.RegisterType == "holding" || pkt.RegisterType == "input") && !pkt.CRCValid {
		c.badCRC.Add(1)
		return false
	}
	return true
}

// DroppedBadCRC returns how many register frames were dropped for a bad CRC.
func (c *Client) DroppedBadCRC() uint64 {
	return c.badCRC.Load()
}

func (c *Client) updateRegisters(pkt *Packet) {
	if pkt.Registers == nil {
		return
	}
	switch pkt.RegisterType {
	case "holding":
		c.holdingMu.Lock()
		for k, v := range pkt.Registers {
			c.holding[k] = v
		}
		c.holdingMu.Unlock()
	case "input":
		c.inputMu.Lock()
		for k, v := range pkt.Registers {
			c.input[k] = v
		}
		c.inputMu.Unlock()
	}
}

// GetHolding returns the current value of a holding register.
func (c *Client) GetHolding(reg uint16) (uint16, bool) {
	c.holdingMu.RLock()
	defer c.holdingMu.RUnlock()
	v, ok := c.holding[reg]
	return v, ok
}

// GetInput returns the current value of an input register.
func (c *Client) GetInput(reg uint16) (uint16, bool) {
	c.inputMu.RLock()
	defer c.inputMu.RUnlock()
	v, ok := c.input[reg]
	return v, ok
}

// AllHolding returns a copy of all holding registers.
func (c *Client) AllHolding() map[uint16]uint16 {
	c.holdingMu.RLock()
	defer c.holdingMu.RUnlock()
	m := make(map[uint16]uint16, len(c.holding))
	for k, v := range c.holding {
		m[k] = v
	}
	return m
}

// AllInput returns a copy of all input registers.
func (c *Client) AllInput() map[uint16]uint16 {
	c.inputMu.RLock()
	defer c.inputMu.RUnlock()
	m := make(map[uint16]uint16, len(c.input))
	for k, v := range c.input {
		m[k] = v
	}
	return m
}

// ReadHold sends a ReadHold request to the inverter.
// The response will be received asynchronously via Listen().
func (c *Client) ReadHold(startReg, count uint16) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("not connected")
	}

	pkt := BuildReadHold(c.datalog, c.serial, startReg, count)
	_, err := c.conn.Write(pkt)
	if err != nil {
		return fmt.Errorf("write ReadHold request: %w", err)
	}
	return nil
}

// ReadHoldingRange requests count holding registers starting at start and
// blocks until responses covering the whole range arrive or timeout elapses.
// Cached values for the range are discarded first, so a successful result
// always reflects data received after the request — safe for write
// verification. The connection stays open. Must not be used concurrently
// with Listen on the same client.
func (c *Client) ReadHoldingRange(start, count uint16, timeout time.Duration) (map[uint16]uint16, error) {
	if c.conn == nil {
		return nil, fmt.Errorf("not connected")
	}
	end := start + count - 1

	c.holdingMu.Lock()
	for r := start; r <= end; r++ {
		delete(c.holding, r)
	}
	c.holdingMu.Unlock()

	if err := c.ReadHold(start, count); err != nil {
		return nil, err
	}

	collect := func() (map[uint16]uint16, bool) {
		result := make(map[uint16]uint16, count)
		for r := start; r <= end; r++ {
			if v, ok := c.GetHolding(r); ok {
				result[r] = v
			}
		}
		return result, len(result) == int(count)
	}

	deadline := time.Now().Add(timeout)
	tmp := make([]byte, 4096)
	for {
		if err := c.conn.SetReadDeadline(deadline); err != nil {
			return nil, err
		}
		n, err := c.conn.Read(tmp)
		if err != nil {
			got, _ := collect()
			return got, fmt.Errorf("read h%d-h%d: %d of %d registers received: %w", start, end, len(got), count, err)
		}
		c.rbuf = append(c.rbuf, tmp[:n]...)
		packets, consumed := FindPackets(c.rbuf)
		c.rbuf = c.rbuf[consumed:]
		for _, pkt := range packets {
			if c.accept(pkt) {
				c.updateRegisters(pkt)
			}
		}
		if got, ok := collect(); ok {
			return got, nil
		}
	}
}

// ReadInput sends a ReadInput request to the inverter.
// The response will be received asynchronously via Listen().
func (c *Client) ReadInput(startReg, count uint16) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("not connected")
	}

	pkt := BuildReadInput(c.datalog, c.serial, startReg, count)
	_, err := c.conn.Write(pkt)
	if err != nil {
		return fmt.Errorf("write ReadInput request: %w", err)
	}
	return nil
}

// WriteSingle sends a WriteSingle request to write a single holding register.
// Performs safety checks before writing:
// - Rejects registers not on the write allowlist and out-of-range values
// - Rejects writes to protected registers (25-53)
// - Enforces rate limiting (max 10 writes/minute, per client)
// - Records all write attempts in an in-memory log
func (c *Client) WriteSingle(reg, value uint16) error {
	// Safety checks
	if err := ValidateWrite(reg, value); err != nil {
		return err
	}
	if err := c.guard.Check(reg); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("not connected")
	}

	// Get current value for logging
	c.holdingMu.RLock()
	oldVal := c.holding[reg]
	c.holdingMu.RUnlock()

	// Build and send packet
	pkt := BuildWriteSingle(c.datalog, c.serial, reg, value)
	_, err := c.conn.Write(pkt)

	// Record the write attempt
	c.guard.Record(reg, oldVal, value, err == nil)

	if err != nil {
		return fmt.Errorf("write register %d: %w", reg, err)
	}
	return nil
}

// WriteGuardStats returns the current write guard statistics.
func (c *Client) WriteGuardStats() (writesInLastMinute int, recentWrites []WriteLogEntry) {
	return c.guard.WritesInLastMinute(), c.guard.RecentWrites(10)
}

// Placeholder serials used when nothing better is known. Requests built with
// these are silently dropped by the dongle when they don't match the real
// device serials.
const (
	PlaceholderDatalog = "AAAAAAAAAA"
	PlaceholderSerial  = "1234567890"
)

// DetectTimeout bounds how long Connect listens for a broadcast frame to
// learn the real serials. Dongles stream register frames every ~3s while a
// poller is active, but send heartbeats (~2min apart) when idle.
const DetectTimeout = 3 * time.Second

// GetDatalogSerial returns the datalogger serial used for outgoing requests.
func (c *Client) GetDatalogSerial() string { return c.datalog }

// GetInverterSerial returns the inverter serial used for outgoing requests.
func (c *Client) GetInverterSerial() string { return c.serial }

// isTimeoutErr reports whether err is a net timeout (e.g. the detection
// read deadline expiring on an idle link).
func isTimeoutErr(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return ne.Timeout()
	}
	return false
}

// Package luxtest is a stand-in for the WiFi dongle: a TCP server on
// localhost that answers read requests from register values a test sets.
// Nothing in it reaches a real inverter.
package luxtest

import (
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/jefflaplante/lux/internal/lux"
)

// Dongle answers ReadInput and ReadHold requests from Input and Holding.
type Dongle struct {
	ln net.Listener

	mu      sync.Mutex
	input   map[uint16]uint16
	holding map[uint16]uint16
	// Reads counts the read requests answered.
	reads int
	// silent stops answering, as a dongle that has gone away.
	silent bool
	writes [][2]uint16
}

// Writes are the register writes the dongle took, [register, value].
func (d *Dongle) Writes() [][2]uint16 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([][2]uint16(nil), d.writes...)
}

// Start listens on a free port of 127.0.0.1 until the test ends.
func Start(t testing.TB) *Dongle {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &Dongle{ln: ln, input: map[uint16]uint16{}, holding: map[uint16]uint16{}}
	go d.serve()
	t.Cleanup(func() { ln.Close() })
	return d
}

// Host and Port are where the dongle listens.
func (d *Dongle) Host() string { return "127.0.0.1" }

// Port is the dongle's TCP port.
func (d *Dongle) Port() int {
	_, p, _ := net.SplitHostPort(d.ln.Addr().String())
	n, _ := strconv.Atoi(p)
	return n
}

// SetInput sets input registers from start on.
func (d *Dongle) SetInput(start uint16, values ...uint16) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, v := range values {
		d.input[start+uint16(i)] = v
	}
}

// SetHolding sets holding registers from start on.
func (d *Dongle) SetHolding(start uint16, values ...uint16) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, v := range values {
		d.holding[start+uint16(i)] = v
	}
}

// Holding is a holding register's value.
func (d *Dongle) Holding(reg uint16) uint16 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.holding[reg]
}

// Reads is how many read requests the dongle has answered.
func (d *Dongle) Reads() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads
}

// Silence makes the dongle accept connections and answer nothing.
func (d *Dongle) Silence() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.silent = true
}

func (d *Dongle) serve() {
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			return
		}
		go d.handle(conn)
	}
}

func (d *Dongle) handle(conn net.Conn) {
	defer conn.Close()
	req := make([]byte, 38)
	for {
		if _, err := io.ReadFull(conn, req); err != nil {
			return
		}
		fn := req[21]
		start := binary.LittleEndian.Uint16(req[32:34])
		count := binary.LittleEndian.Uint16(req[34:36])
		d.mu.Lock()
		if d.silent {
			d.mu.Unlock()
			continue
		}
		if fn == lux.ModbusWriteSingle {
			// start is the register, count the value; no answer is needed.
			d.holding[start] = count
			d.writes = append(d.writes, [2]uint16{start, count})
			d.mu.Unlock()
			continue
		}
		var src map[uint16]uint16
		switch fn {
		case lux.ModbusReadInput:
			src = d.input
		case lux.ModbusReadHolding:
			src = d.holding
		}
		var resp []byte
		if src != nil {
			d.reads++
			vals := make([]uint16, count)
			for i := range vals {
				vals[i] = src[start+uint16(i)]
			}
			resp = Response(fn, start, vals)
		}
		d.mu.Unlock()
		if resp != nil {
			if _, err := conn.Write(resp); err != nil {
				return
			}
		}
	}
}

// Response is the dongle's answer to a read: a TranslatedData frame with
// the values from start on.
func Response(fn byte, start uint16, values []uint16) []byte {
	valueLen := len(values) * 2
	total := 35 + valueLen + 2
	pkt := make([]byte, total)
	pkt[0], pkt[1] = lux.Header[0], lux.Header[1]
	binary.LittleEndian.PutUint16(pkt[2:4], 5)
	binary.LittleEndian.PutUint16(pkt[4:6], uint16(total-6))
	pkt[6] = 0x01
	pkt[7] = lux.FuncTranslatedData
	copy(pkt[8:18], "AAAAAAAAAA")
	binary.LittleEndian.PutUint16(pkt[18:20], uint16(total-20))
	pkt[20] = 0x01
	pkt[21] = fn
	copy(pkt[22:32], "1234567890")
	binary.LittleEndian.PutUint16(pkt[32:34], start)
	pkt[34] = byte(valueLen)
	for i, v := range values {
		binary.LittleEndian.PutUint16(pkt[35+i*2:], v)
	}
	crc := lux.CRC16Modbus(pkt[20 : total-2])
	binary.LittleEndian.PutUint16(pkt[total-2:], crc)
	return pkt
}

// Household sets a plausible afternoon: sun on two strings, the battery
// charging at 84%, a little export, and an AC charge window at night.
func (d *Dongle) Household() {
	d.SetInput(0,
		12,            // status: PV on-grid (raw code, whatever it names)
		3812, 3755, 0, // PV volts ×10
		532,              // battery volts ×10
		uint16(99<<8|84), // SOH 99, SOC 84
		0,                // fault
		3120, 2980, 0,    // PV watts
		2100, 0, // battery charge, discharge
		2405, 0, 0, 6000, // grid volts, freq
		3900, 0, 0, 990, // inverter, rectifier, current, pf
		0, 0, 0, 0, 0, 0, // EPS
		850, 0, // to grid, from grid
		181, 172, 0, // PV kWh today ×10
		295, 12, // inverter, rectifier today
		142, 61, // battery charged, discharged today
		0,      // EPS today
		48, 35, // export, import today
	)
	d.SetInput(64, 41, 38, 36)
	// Register 21: AC charge (7) and the grid protections the inverter
	// runs with (4 AntiIsland, 5 NeutralDetect).
	d.SetHolding(21, 1<<7|1<<4|1<<5)
	// AC charge: 100% power, stop at 90%, 23:00 to 06:00 in period 1.
	d.SetHolding(66, 100, 90, 0<<8|23, 0<<8|6)
	// Forced discharge: 4 kW (h82 is watts), down to 20%, 17:30 to 20:00,
	// switched off.
	d.SetHolding(82, 4000, 20, 30<<8|17, 0<<8|20)
}

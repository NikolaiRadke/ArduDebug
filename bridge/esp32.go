package main

// ESP32 (classic, Xtensa) with the ArduDebug ESP32 package: the GDB stub runs
// in the sketch's debug build (core/esp32/ardudebug/gdb_stub.c) and speaks the
// same protocol as the AVR stub (marker byte 0x02, output packets, input 0x01,
// pause 0x03). Different from the AVR:
//   - Reset through the auto-reset circuit of the dev boards: RTS pulls EN
//     low, DTR pulls IO0 low (download mode). Both are released on opening.
//   - Pause stops in sketch code only. Which addresses are sketch code the
//     stub can't know (the linker scatters the functions), so the bridge
//     reads them from the DWARF data of the debug build and writes them into
//     the stub's table ad_sketch_ranges.
//   - The program check compares the code in flash (IROM), see flashSegments.

import (
	"debug/dwarf"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"go.bug.st/serial"
)

// esp32Mode: the selected board is an ESP32 (build.mcu esp32).
var esp32Mode bool

func isESP32(mcu string) bool { return mcu == "esp32" }

// esp32FastBaud: the stub switches to it right after acknowledging the
// marker byte (AD_FAST_BAUD in gdb_stub.c). Bootloader and stub start with
// baudRate (115200).
const esp32FastBaud = 921600

// esp32SetBaud switches the port; the modem lines stay as they are.
func esp32SetBaud(p serial.Port, baud int) {
	if err := p.SetMode(&serial.Mode{BaudRate: baud,
		InitialStatusBits: &serial.ModemOutputBits{DTR: false, RTS: false}}); err != nil {
		mark("baud %d: %v", baud, err)
		return
	}
	mark("baud %d", baud)
}

// linesOff switches RTS off first, then DTR, in two steps. Linux switches
// both on when opening; both off in one step can glitch EN through the
// auto-reset circuit (the ESP32 then ran three times slower until the next
// reset). This order passes through "only DTR on" (IO0 low, harmless while
// running), never through "only RTS on" (EN low).
func linesOff(p serial.Port) {
	p.SetRTS(false)
	p.SetDTR(false)
}

// openSerial opens a port. linesOff: DTR and RTS are to end up off. Linux
// and macOS switch both on when opening anyway (linesOff then switches them
// off in a safe order); Windows sets them directly, so there they are opened
// off right away, without a change at all.
func openSerial(name string, baud int, linesOffWanted bool) (serial.Port, error) {
	m := &serial.Mode{BaudRate: baud}
	if linesOffWanted && runtime.GOOS == "windows" {
		m.InitialStatusBits = &serial.ModemOutputBits{DTR: false, RTS: false}
	}
	return serial.Open(name, m)
}

// esp32Reset restarts the ESP32 into the sketch: EN low while IO0 stays high.
func esp32Reset(p serial.Port) {
	p.SetDTR(false) // IO0 high: normal boot, no download mode
	p.SetRTS(true)  // EN low: reset
	time.Sleep(100 * time.Millisecond)
	p.SetRTS(false) // EN high: the ESP32 starts
}

// Address ranges of the ESP32's memory as the CPU sees it.
const (
	esp32IROMStart = 0x400C2000 // code in flash
	esp32IROMEnd   = 0x40C00000
)

// esp32FlashSegments: the code in flash (IROM), limited to _text_start ..
// _text_end, which the stub reads. Not the constants (DROM): esptool writes
// the checksum of the ELF file into the app description at its start.
func esp32FlashSegments(f *elf.File) ([]segment, error) {
	lo, hi := uint64(esp32IROMStart), uint64(esp32IROMEnd)
	if syms, err := f.Symbols(); err == nil {
		for _, s := range syms {
			switch s.Name {
			case "_text_start":
				lo = max(lo, s.Value)
			case "_text_end":
				hi = min(hi, s.Value)
			}
		}
	}
	var segs []segment
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD || p.Filesz == 0 {
			continue
		}
		start, end := max(p.Vaddr, lo), min(p.Vaddr+p.Filesz, hi)
		if start >= end {
			continue
		}
		data := make([]byte, end-start)
		if _, err := p.ReadAt(data, int64(start-p.Vaddr)); err != nil {
			return nil, err
		}
		segs = append(segs, segment{addr: uint32(start), data: data})
	}
	if len(segs) == 0 {
		return nil, errors.New("no code in flash in the ELF file")
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].addr < segs[j].addr })
	return segs, nil
}

// maxSketchRanges: size of the stub's table (AD_RANGES in gdb_stub.c).
const maxSketchRanges = 16

// addrRange: code from lo up to (not including) hi.
type addrRange struct{ lo, hi uint64 }

// sketchRanges reads from the DWARF data where the code of the sketch's own
// files lies: the compile units under <build path>/sketch.
func sketchRanges(f *elf.File, elfPath string) ([]addrRange, error) {
	d, err := f.DWARF()
	if err != nil {
		return nil, err
	}
	sketchDir := filepath.Join(filepath.Dir(elfPath), "sketch") + string(filepath.Separator)
	var rs []addrRange
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			return nil, err
		}
		if e == nil {
			break
		}
		if e.Tag != dwarf.TagCompileUnit {
			r.SkipChildren()
			continue
		}
		name, _ := e.Val(dwarf.AttrName).(string)
		if dir, _ := e.Val(dwarf.AttrCompDir).(string); name != "" && !filepath.IsAbs(name) {
			name = filepath.Join(dir, name)
		}
		r.SkipChildren()
		if !strings.HasPrefix(filepath.Clean(name), sketchDir) {
			continue
		}
		cr, err := d.Ranges(e)
		if err != nil {
			return nil, err
		}
		for _, x := range cr {
			if x[1] > x[0] {
				rs = append(rs, addrRange{x[0], x[1]})
			}
		}
	}
	if len(rs) == 0 {
		return nil, errors.New("no sketch code found in the DWARF data")
	}
	return mergeRanges(rs, maxSketchRanges), nil
}

// mergeRanges sorts the ranges, joins overlapping ones and then closes the
// smallest gaps until at most max remain. A closed gap adds some foreign
// code; a pause may then stop there, which does no harm.
func mergeRanges(rs []addrRange, max int) []addrRange {
	sort.Slice(rs, func(i, j int) bool { return rs[i].lo < rs[j].lo })
	out := []addrRange{rs[0]}
	for _, x := range rs[1:] {
		last := &out[len(out)-1]
		if x.lo <= last.hi {
			last.hi = maxU(last.hi, x.hi)
		} else {
			out = append(out, x)
		}
	}
	for len(out) > max {
		k := 0
		for i := 1; i < len(out)-1; i++ {
			if out[i+1].lo-out[i].hi < out[k+1].lo-out[k].hi {
				k = i
			}
		}
		out[k].hi = out[k+1].hi
		out = append(out[:k+1], out[k+2:]...)
	}
	return out
}

func maxU(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// stubRequester sends one packet to the stub and returns its answer.
type stubRequester func(body string) (string, error)

// writeMem writes data to the board's RAM through the stub ("M" packet).
func writeMem(request stubRequester, addr uint32, data []byte) error {
	body := fmt.Sprintf("M%x,%x:%x", addr, len(data), data)
	reply, err := request(body)
	if err != nil {
		return err
	}
	if reply != "OK" {
		return fmt.Errorf("the stub answered %s", reply)
	}
	return nil
}

// esp32SendRanges writes the sketch's address ranges into the stub's table,
// the count last, so the stub never sees a half written table.
func esp32SendRanges(request stubRequester, elfPath string) (int, error) {
	f, err := elf.Open(elfPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var tableAddr, countAddr uint32
	syms, err := f.Symbols()
	if err != nil {
		return 0, err
	}
	for _, s := range syms {
		switch s.Name {
		case "ad_sketch_ranges":
			tableAddr = uint32(s.Value)
		case "ad_sketch_count":
			countAddr = uint32(s.Value)
		}
	}
	if tableAddr == 0 || countAddr == 0 {
		return 0, errors.New("the debug build has no stub (ad_sketch_ranges missing)")
	}
	rs, err := sketchRanges(f, elfPath)
	if err != nil {
		return 0, err
	}
	table := make([]byte, 0, 8*len(rs))
	for _, x := range rs {
		table = binary.LittleEndian.AppendUint32(table, uint32(x.lo))
		table = binary.LittleEndian.AppendUint32(table, uint32(x.hi))
		mark("sketch code 0x%08x..0x%08x", x.lo, x.hi)
	}
	if err := writeMem(request, tableAddr, table); err != nil {
		return 0, err
	}
	count := binary.LittleEndian.AppendUint32(nil, uint32(len(rs)))
	return len(rs), writeMem(request, countAddr, count)
}

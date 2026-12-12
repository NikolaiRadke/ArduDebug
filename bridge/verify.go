package main

// Checks before a session that the program on the board is the sketch that
// is debugged. Otherwise breakpoints and variables would refer to another
// program, e.g. when the IDE uploaded to another port than the bridge found.
// The bridge reads a few chunks of flash through the stub and compares them
// with the ELF file of the build.

import (
	"bytes"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"go.bug.st/serial"
)

const (
	verifyChunks    = 16
	verifyChunkSize = 32 // the stub's buffer takes up to 46 bytes per reply
	verifyTimeout   = 2 * time.Second
	sramOffset      = 0x800000 // GDB addresses of the SRAM; flash is below
)

// ideELF reads "ardudebug_elf PATH" from the arguments: the debug build. It
// is an argument of its own, so the path may contain spaces. "" if not passed.
func ideELF(args []string) string {
	for _, a := range args {
		if rest, ok := strings.CutPrefix(a, "ardudebug_elf "); ok {
			path := strings.TrimSpace(rest)
			if path == "" || strings.Contains(path, "{") {
				return ""
			}
			return path
		}
	}
	return ""
}

// segment: bytes of the flash image at an address.
type segment struct {
	addr uint32
	data []byte
}

// flashSegments returns the parts of the ELF file that go to flash: the
// program and the initial values of variables (at their load address).
func flashSegments(path string) ([]segment, error) {
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if esp32Mode {
		return esp32FlashSegments(f)
	}
	var segs []segment
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD || p.Filesz == 0 || p.Paddr >= sramOffset {
			continue
		}
		data := make([]byte, p.Filesz)
		if _, err := p.ReadAt(data, 0); err != nil {
			return nil, err
		}
		segs = append(segs, segment{addr: uint32(p.Paddr), data: data})
	}
	if len(segs) == 0 {
		return nil, errors.New("no program in " + path)
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].addr < segs[j].addr })
	return segs, nil
}

// sampleSegments picks chunks spread evenly over the segments, including
// the very end, where programs of different length differ for sure.
func sampleSegments(segs []segment) []segment {
	total := 0
	for _, s := range segs {
		total += len(s.data)
	}
	// at returns the chunk that starts at offset off of all segments together
	at := func(off int) segment {
		for _, s := range segs {
			if off < len(s.data) {
				end := min(off+verifyChunkSize, len(s.data))
				return segment{addr: s.addr + uint32(off), data: s.data[off:end]}
			}
			off -= len(s.data)
		}
		return segment{}
	}
	if total <= verifyChunkSize {
		return []segment{at(0)}
	}
	var chunks []segment
	last := -1
	for i := 0; i < verifyChunks; i++ {
		off := i * (total - verifyChunkSize) / (verifyChunks - 1)
		if off == last {
			continue
		}
		last = off
		chunks = append(chunks, at(off))
	}
	// the last bytes of the last segment
	s := segs[len(segs)-1]
	if n := len(s.data); n > 0 {
		from := max(n-verifyChunkSize, 0)
		chunks = append(chunks, segment{addr: s.addr + uint32(from), data: s.data[from:]})
	}
	return chunks
}

// stubPort: what readFlash needs of the serial port.
type stubPort interface {
	io.ReadWriter
	SetReadTimeout(time.Duration) error
}

// readFlash reads n bytes of flash through the stub with a GDB "m" packet.
func readFlash(port stubPort, addr uint32, n int) ([]byte, error) {
	text, err := stubRequest(port, fmt.Sprintf("m%x,%x", addr, n))
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(text, "E") {
		return nil, fmt.Errorf("the stub answered %s", text)
	}
	return hex.DecodeString(text)
}

// stubRequest sends one GDB packet to the stub and returns its answer.
func stubRequest(port stubPort, body string) (string, error) {
	var sum byte
	for i := 0; i < len(body); i++ {
		sum += body[i]
	}
	if _, err := (traced{port, "VFY->"}).Write([]byte(fmt.Sprintf("$%s#%02x", body, sum))); err != nil {
		return "", err
	}
	// Answer: "+" (ack), then "$<text>#<checksum>"
	var reply bytes.Buffer
	inPacket, after := false, -1
	buf := make([]byte, 64)
	port.SetReadTimeout(50 * time.Millisecond)
	defer port.SetReadTimeout(serial.NoTimeout)
	for deadline := time.Now().Add(verifyTimeout); time.Now().Before(deadline); {
		k, err := port.Read(buf)
		if err != nil {
			return "", err
		}
		logData("<-VFY", buf[:k])
		for _, b := range buf[:k] {
			switch {
			case after >= 0:
				after++
				if after == 2 {
					port.Write([]byte("+"))
					return rleDecode(reply.String()), nil
				}
			case b == '$':
				inPacket = true
				reply.Reset()
			case inPacket && b == '#':
				after = 0
			case inPacket:
				reply.WriteByte(b)
			}
		}
	}
	return "", errors.New("no answer from the stub")
}

// verifyFlash compares the program on the board with the ELF file. err means
// it could not be checked.
func verifyFlash(port stubPort, path string) (same bool, err error) {
	segs, err := flashSegments(path)
	if err != nil {
		return false, err
	}
	return compareFlash(port, sampleSegments(segs))
}

func compareFlash(port stubPort, chunks []segment) (bool, error) {
	for _, c := range chunks {
		got, err := readFlash(port, c.addr, len(c.data))
		if err != nil {
			return false, err
		}
		if !bytes.Equal(got, c.data) {
			mark("flash differs at 0x%x", c.addr)
			return false, nil
		}
	}
	return true, nil
}

// rleDecode expands GDB's run-length encoding: "X*n" stands for X followed
// by n-29 more X. The ESP32 stub uses it; the AVR stub doesn't.
func rleDecode(s string) string {
	if !strings.Contains(s, "*") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '*' && i > 0 && i+1 < len(s) {
			b.WriteString(strings.Repeat(s[i-1:i], int(s[i+1])-29))
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

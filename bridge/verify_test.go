package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// fakeStub answers "m" packets from a flash image like avr8-stub does.
type fakeStub struct {
	flash []byte
	out   bytes.Buffer
}

var mPacket = regexp.MustCompile(`^\$m([0-9a-f]+),([0-9a-f]+)#`)

func (f *fakeStub) Write(p []byte) (int, error) {
	if m := mPacket.FindSubmatch(p); m != nil {
		var addr, n int
		fmt.Sscanf(string(m[1]), "%x", &addr)
		fmt.Sscanf(string(m[2]), "%x", &n)
		if addr+n > len(f.flash) {
			f.out.WriteString("+$E05#aa")
		} else {
			f.out.WriteString("+$" + hex.EncodeToString(f.flash[addr:addr+n]) + "#00")
		}
	}
	return len(p), nil
}

func (f *fakeStub) Read(p []byte) (int, error) {
	if f.out.Len() == 0 {
		time.Sleep(time.Millisecond)
		return 0, nil
	}
	return f.out.Read(p)
}

func (f *fakeStub) SetReadTimeout(time.Duration) error { return nil }

func TestIdeELF(t *testing.T) {
	args := []string{"-c", "gdb_port 50000", "-c", "ardudebug_port {debug.port} ardudebug_mcu atmega328p",
		"-c", "ardudebug_elf C:/Users/Max Muster/AppData/Local/arduino/sketches/X/test.ino.elf"}
	if got := ideELF(args); got != "C:/Users/Max Muster/AppData/Local/arduino/sketches/X/test.ino.elf" {
		t.Errorf("ideELF = %q", got)
	}
	if ideELF([]string{"-c", "ardudebug_elf {build.path}/x.elf"}) != "" || ideELF(nil) != "" {
		t.Error("unsubstituted or missing path not ignored")
	}
}

func TestSampleSegments(t *testing.T) {
	segs := []segment{{0, make([]byte, 1000)}, {1000, make([]byte, 10)}}
	chunks := sampleSegments(segs)
	last := chunks[len(chunks)-1]
	if last.addr+uint32(len(last.data)) != 1010 {
		t.Errorf("last chunk ends at %d", last.addr+uint32(len(last.data)))
	}
	for _, c := range chunks {
		if len(c.data) == 0 || len(c.data) > verifyChunkSize {
			t.Errorf("chunk at %d has %d bytes", c.addr, len(c.data))
		}
	}
	if n := len(sampleSegments([]segment{{0, make([]byte, 5)}})); n != 1 {
		t.Errorf("tiny image: %d chunks", n)
	}
}

// TestVerifyFlash builds a small AVR program (needs avr-gcc) and checks it
// against the flash image that avr-objcopy makes of it.
func TestVerifyFlash(t *testing.T) {
	gcc, err := exec.LookPath("avr-gcc")
	if err != nil {
		t.Skip("avr-gcc not found")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "t.c")
	os.WriteFile(src, []byte(`int x = 42; char msg[] = "initial values in flash";
int main(void) { volatile int y = x + msg[3]; for (;;) y++; }`), 0o644)
	elfPath := filepath.Join(dir, "t.elf")
	if out, err := exec.Command(gcc, "-mmcu=atmega328p", "-Os", "-o", elfPath, src).CombinedOutput(); err != nil {
		t.Fatalf("avr-gcc: %v %s", err, out)
	}
	bin := filepath.Join(dir, "t.bin")
	if out, err := exec.Command("avr-objcopy", "-O", "binary", "-R", ".eeprom", elfPath, bin).CombinedOutput(); err != nil {
		t.Fatalf("avr-objcopy: %v %s", err, out)
	}
	image, _ := os.ReadFile(bin)

	same, err := verifyFlash(&fakeStub{flash: image}, elfPath)
	if err != nil || !same {
		t.Fatalf("same program: same=%v err=%v", same, err)
	}
	// Another program: here the initial values at the very end differ
	other := append([]byte(nil), image...)
	other[len(other)-2] ^= 0xff
	if same, err := verifyFlash(&fakeStub{flash: other}, elfPath); err != nil || same {
		t.Errorf("changed program: same=%v err=%v", same, err)
	}
	// A shorter program on the board: the stub cannot read that far
	if same, err := verifyFlash(&fakeStub{flash: image[:len(image)/2]}, elfPath); err == nil && same {
		t.Error("shorter program taken as the same")
	}
}

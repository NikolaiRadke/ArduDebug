package main

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// forwardFiltered passes the data from the stub on to GDB. Output packets
// of the program ($O<hex>#xx) are intercepted and written as text to the
// bridge's terminal, the way the serial monitor would show them.
// Late acknowledgements (0x02) of the stub don't go to GDB but to onReady.
// While tap is active, the stub's answers go to the bridge instead of GDB.
func forwardFiltered(gdb io.Writer, stub io.Reader, out io.Writer, onStop, onReady func(), tap *packetTap) {
	r := bufio.NewReader(stub)
	for {
		b, err := r.ReadByte()
		if err != nil {
			return
		}
		if b == readyMark {
			if onReady != nil {
				onReady()
			}
			continue
		}
		if b != '$' {
			if !tap.active() {
				gdb.Write([]byte{b}) // e.g. '+' or '-'
			}
			continue
		}
		// read the packet up to '#', then the two checksum characters
		pkt := []byte{'$'}
		for b != '#' {
			if b, err = r.ReadByte(); err != nil {
				return
			}
			pkt = append(pkt, b)
		}
		for i := 0; i < 2; i++ {
			if b, err = r.ReadByte(); err != nil {
				return
			}
			pkt = append(pkt, b)
		}
		payload := pkt[1 : len(pkt)-3]
		if len(payload) > 0 && (payload[0] == 'T' || payload[0] == 'S') {
			onStop() // stop reply of the stub
		}
		if text, ok := outputText(payload); ok {
			out.Write(text)
			continue
		}
		if tap.take(payload) {
			continue
		}
		gdb.Write(pkt)
	}
}

// outputText recognizes "O" + hex text. "OK" is not an output packet.
func outputText(p []byte) ([]byte, bool) {
	if len(p) < 3 || p[0] != 'O' || (len(p)-1)%2 != 0 {
		return nil, false
	}
	text, err := hex.DecodeString(string(p[1:]))
	return text, err == nil
}

// packetTap lets the bridge itself talk to the stub during a session, while
// GDB waits (after "monitor reset"): the answers that forwardFiltered reads
// go to the bridge instead of GDB.
type packetTap struct {
	mu sync.Mutex
	ch chan []byte
}

func (t *packetTap) active() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ch != nil
}

// take passes an answer to a waiting request; false if none is waiting.
func (t *packetTap) take(payload []byte) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ch == nil {
		return false
	}
	select {
	case t.ch <- append([]byte(nil), payload...):
	default:
	}
	return true
}

// request sends one packet to the stub through w and waits for the answer.
func (t *packetTap) request(w io.Writer, body string) (string, error) {
	ch := make(chan []byte, 1)
	t.mu.Lock()
	t.ch = ch
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.ch = nil
		t.mu.Unlock()
	}()
	var sum byte
	for i := 0; i < len(body); i++ {
		sum += body[i]
	}
	if _, err := w.Write([]byte(fmt.Sprintf("$%s#%02x", body, sum))); err != nil {
		return "", err
	}
	select {
	case p := <-ch:
		w.Write([]byte("+"))
		return rleDecode(string(p)), nil
	case <-time.After(verifyTimeout):
		return "", errors.New("no answer from the stub")
	}
}

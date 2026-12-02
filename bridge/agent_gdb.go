package main

// GDB/MI control for the agent command "run": sends commands to avr-gdb,
// waits for their results and for the program to stop.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const gdbCommandTimeout = 15 * time.Second

type miResult struct {
	status string // done, running, connected, error, exit
	body   string
	seq    int // number of results GDB had sent up to and with this one
}

// stopRecord: a *stopped record and the number of results before it.
type stopRecord struct {
	line string
	seq  int
}

// gdbMI: avr-gdb in machine interface mode.
type gdbMI struct {
	proc    *child
	stdin   io.WriteCloser
	mu      sync.Mutex
	token   int
	pending map[int]chan miResult
	results int
	stops   chan stopRecord
	dead    chan struct{}
	serial  *collector
}

var miResultLine = regexp.MustCompile(`^(\d+)\^(\w+)(?:,(.*))?$`)

// startGDB starts avr-gdb with the debug build. Target output that GDB
// passes on goes to serial.
func startGDB(gdbPath, elf string, serial *collector) (*gdbMI, error) {
	cmd := exec.Command(gdbPath, "--interpreter=mi2", "-nx", "-q", elf)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	proc, err := startChild(cmd, false)
	if err != nil {
		return nil, err
	}
	g := &gdbMI{proc: proc, stdin: stdin, pending: map[int]chan miResult{},
		stops: make(chan stopRecord, 16), dead: make(chan struct{}), serial: serial}
	go g.read()
	return g, nil
}

func (g *gdbMI) read() {
	defer close(g.dead)
	sc := bufio.NewScanner(g.proc.out)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if m := miResultLine.FindStringSubmatch(line); m != nil {
			token, _ := strconv.Atoi(m[1])
			g.mu.Lock()
			g.results++
			seq := g.results
			ch := g.pending[token]
			delete(g.pending, token)
			g.mu.Unlock()
			if ch != nil {
				ch <- miResult{status: m[2], body: m[3], seq: seq}
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "*stopped"):
			g.mu.Lock()
			seq := g.results
			g.mu.Unlock()
			select {
			case g.stops <- stopRecord{line: line, seq: seq}:
			default:
			}
		case strings.HasPrefix(line, `@"`):
			value, _ := readMIString(line, 1)
			g.serial.add(value)
		}
	}
}

// send runs an MI command and waits for its result.
func (g *gdbMI) send(command string) (miResult, error) {
	g.mu.Lock()
	g.token++
	token := g.token
	ch := make(chan miResult, 1)
	g.pending[token] = ch
	g.mu.Unlock()
	forget := func() {
		g.mu.Lock()
		delete(g.pending, token)
		g.mu.Unlock()
	}
	if _, err := fmt.Fprintf(g.stdin, "%d%s\n", token, command); err != nil {
		forget()
		return miResult{}, errors.New("GDB stopped")
	}
	timer := time.NewTimer(gdbCommandTimeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r, nil
	case <-g.dead:
		select {
		case r := <-ch:
			return r, nil
		default:
		}
		forget()
		return miResult{}, errors.New("GDB stopped")
	case <-timer.C:
		forget()
		return miResult{}, fmt.Errorf("GDB did not answer: %s", command)
	}
}

// console runs a GDB console command, e.g. "skip -gfi */cores/arduino/*".
func (g *gdbMI) console(command string) (miResult, error) {
	return g.send(`-interpreter-exec console "` + miQuote(command) + `"`)
}

// waitForStop waits for the program to stop after the command whose result
// was after (its seq); older stop records, e.g. the one GDB sends when it
// connects, are dropped. "" on timeout.
func (g *gdbMI) waitForStop(after miResult, timeout time.Duration) string {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case stop := <-g.stops:
			if stop.seq >= after.seq {
				return stop.line
			}
		case <-timer.C:
			return ""
		case <-g.dead:
			return ""
		}
	}
}

// clearStops drops stop records nobody waited for (e.g. after connecting).
func (g *gdbMI) clearStops() {
	for {
		select {
		case <-g.stops:
		default:
			return
		}
	}
}

func (g *gdbMI) stop() {
	g.stdin.Close()
	g.proc.stop()
}

// miQuote escapes a string for a quoted MI argument.
func miQuote(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`)
}

// readMIString reads a C string from MI output starting at the opening quote
// and returns the value and the index after the closing quote. Octal
// escapes are bytes, so UTF-8 text comes out right.
func readMIString(text string, start int) (string, int) {
	var out []byte
	i := start + 1
	for i < len(text) && text[i] != '"' {
		if text[i] == '\\' && i+1 < len(text) {
			next := text[i+1]
			if next >= '0' && next <= '7' {
				j := i + 1
				for j < len(text) && j < i+4 && text[j] >= '0' && text[j] <= '7' {
					j++
				}
				v, _ := strconv.ParseUint(text[i+1:j], 8, 16)
				out = append(out, byte(v))
				i = j
				continue
			}
			switch next {
			case 'n':
				out = append(out, '\n')
			case 't':
				out = append(out, '\t')
			case 'r':
				out = append(out, '\r')
			default:
				out = append(out, next)
			}
			i += 2
			continue
		}
		out = append(out, text[i])
		i++
	}
	return string(out), i + 1
}

// miField returns the string value of a field like name="..." of an MI
// record, and whether it is there.
func miField(record, field string) (string, bool) {
	loc := regexp.MustCompile(`(^|[,{\[])` + regexp.QuoteMeta(field) + `="`).FindStringIndex(record)
	if loc == nil {
		return "", false
	}
	value, _ := readMIString(record, loc[1]-1)
	return value, true
}

var miVariable = regexp.MustCompile(`\{name="([^"]*)"(?:,arg="1")?(?:,type="(?:[^"\\]|\\.)*")?(?:,value="((?:[^"\\]|\\.)*)")?\}`)

// describeStop: where the program stopped, and the requested values.
func describeStop(g *gdbMI, stop string, prints []string, locals bool) []string {
	file, hasFile := miField(stop, "file")
	line, _ := miField(stop, "line")
	fn, hasFunc := miField(stop, "func")
	var where string
	if hasFile && file != "" {
		where = fmt.Sprintf("%s:%s in %s()", baseName(file), line, fn)
	} else {
		if !hasFunc || fn == "" {
			fn = "?"
		}
		where = fn + "() (no source line, e.g. inside the Arduino core)"
	}
	lines := []string{where}

	for _, expression := range prints {
		r, err := g.send(`-data-evaluate-expression "` + strings.ReplaceAll(expression, `"`, `\"`) + `"`)
		switch {
		case err != nil:
			lines = append(lines, fmt.Sprintf("  %s: %v", expression, err))
		case r.status == "done":
			value, _ := miField(r.body, "value")
			lines = append(lines, fmt.Sprintf("  %s = %s", expression, value))
		default:
			msg, _ := miField(r.body, "msg")
			lines = append(lines, fmt.Sprintf("  %s: %s", expression, msg))
		}
	}
	if locals {
		r, err := g.send("-stack-list-variables --simple-values")
		var parts []string
		if err == nil {
			for _, m := range miVariable.FindAllStringSubmatchIndex(r.body, -1) {
				name := r.body[m[2]:m[3]]
				value := "{…}" // arrays and structs come without a value
				if m[4] >= 0 {
					value, _ = readMIString(`"`+r.body[m[4]:m[5]]+`"`, 0)
				}
				parts = append(parts, name+" = "+value)
			}
		}
		if len(parts) > 0 {
			lines = append(lines, "  locals: "+strings.Join(parts, ", "))
		} else {
			lines = append(lines, "  locals: none")
		}
	}
	return lines
}

package main

// Agent command "serial": reads the board's Serial output for a fixed time
// and prints it, so an agent can check what the sketch does. Works like
// agentuino-serial of Agentuino. "arduino-cli monitor" runs until it is
// interrupted, which would block the agent.
//
//   ardudebug-bridge serial [--seconds 10] [--baud 9600] [--port PORT] [--send TEXT [--no-newline]]
//
// Source: the serial port. If it is busy because an ArduDebug debug session
// holds it, the output comes from the bridge (attached like a Serial Monitor).

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"ardudebug-bridge/handoff"

	"go.bug.st/serial"
)

const (
	serialDefaultSeconds = 10
	serialMaxSeconds     = 60
	serialDefaultBaud    = 9600
	// Opening the port resets an Uno; the bootloader needs a moment before the sketch runs
	serialSendDelay = 2 * time.Second
	// Share of unreadable characters above which the output is probably garbage
	garbageRatio     = 0.3
	serialExitBusy   = 2
	serialExitNoPort = 3
)

const serialUsage = `Usage: ardudebug-bridge serial [--seconds N] [--baud N] [--port PORT] [--send TEXT [--no-newline]]

  --seconds N   read for N seconds (default 10, at most 60)
  --baud N      baud rate, as in Serial.begin() (default 9600)
  --port PORT   serial port (default: default_port in sketch.yaml, or the only connected Arduino)
  --fqbn FQBN   board (default: default_fqbn in sketch.yaml); for an ESP32, DTR and RTS stay off
  --sketch DIR  sketch folder for sketch.yaml (default: the current folder)
  --send TEXT   send TEXT and a newline to the sketch after the start (for Serial.read())
  --no-newline  send TEXT without the newline (for sketches that read single characters)

Works with normal and debug builds (ArduDebug), also during a debug session.
Exit codes: 0 ok, 1 error, 2 port busy, 3 no port found.`

var unreadable = regexp.MustCompile("[^\x20-\x7E\t\r\nÄÖÜäöüß°µ]")

// looksLikeGarbage: is the output mostly unreadable (usually a wrong baud rate)?
func looksLikeGarbage(text string) bool {
	n := utf8.RuneCountInString(text)
	if n == 0 {
		return false
	}
	return float64(len(unreadable.FindAllStringIndex(text, -1)))/float64(n) > garbageRatio
}

// source: something to read the Serial output from and to send input to.
type source interface {
	io.ReadWriteCloser
}

// timedRead reads from src until the time is up. readTimeout sets how long a
// single read may block.
func timedRead(src source, readTimeout func(time.Duration), seconds int, input string) string {
	var out strings.Builder
	start := time.Now()
	deadline := start.Add(time.Duration(seconds) * time.Second)
	sent := input == ""
	buf := make([]byte, 1024)
	for time.Now().Before(deadline) {
		if !sent && time.Since(start) >= serialSendDelay {
			sent = true
			io.WriteString(src, input)
		}
		readTimeout(100 * time.Millisecond)
		n, err := src.Read(buf)
		out.Write(buf[:n])
		if err != nil && !isTimeout(err) {
			break
		}
	}
	return out.String()
}

// serialLines: DTR and RTS on while reading, like the IDE's Serial Monitor
// does for AVR boards. Off for the ESP32 (serial.disableDTR/RTS in its
// boards.txt): there they drive EN and IO0. Switching both off in one step
// left a running ESP32 three times slower until the next reset, see linesOff.
var serialLines = true

// serialMode: like the IDE's Serial Monitor.
func serialMode(baud int) *serial.Mode {
	return &serial.Mode{BaudRate: baud,
		InitialStatusBits: &serial.ModemOutputBits{DTR: serialLines, RTS: serialLines}}
}

// openedPort: the port that is open right now, so that an interrupt (Ctrl-C,
// end by the agent) can still switch DTR and RTS off in the safe order
// instead of leaving it to Linux (see linesOff). Opening holds the lock; the
// signal handler takes it and never gives it back, so the read loop can't
// open the port again (it would take the closed port for a lost board).
var openedPort struct {
	sync.Mutex
	p serial.Port
}

// closeOnSignal: on SIGINT/SIGTERM/SIGHUP the lines go off in order, then exit.
func closeOnSignal() {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		sig := <-sigs
		openedPort.Lock() // kept until the end
		if p := openedPort.p; p != nil {
			linesOff(p)
			p.Close()
		}
		code := 130 // 128 + signal number, as shells report it
		if n, ok := sig.(syscall.Signal); ok {
			code = 128 + int(n)
		}
		os.Exit(code)
	}()
}

// openPortFor opens the port for reading. Ports without modem lines (e.g. a
// pseudo terminal) are opened without setting DTR and RTS.
func openPortFor(port string, baud int) (serial.Port, error) {
	openedPort.Lock()
	defer openedPort.Unlock()
	if !serialLines {
		ser, err := openSerial(port, baud, true)
		if err == nil {
			linesOff(ser)
			openedPort.p = ser
		}
		return ser, err
	}
	ser, err := serial.Open(port, serialMode(baud))
	var pe *serial.PortError
	if err != nil && errors.As(err, &pe) && pe.Code() == serial.InvalidSerialPort {
		ser, err = serial.Open(port, &serial.Mode{BaudRate: baud})
	}
	if err == nil {
		openedPort.p = ser
	}
	return ser, err
}

// notFound: the port does not exist (yet).
func notFound(err error) bool {
	var pe *serial.PortError
	return errors.Is(err, os.ErrNotExist) || (errors.As(err, &pe) && pe.Code() == serial.PortNotFound)
}

// openWaiting opens the port. If it is not there (yet), it waits up to
// reconnectTimeout: a Leonardo restarts after a debug run and comes back on USB.
func openWaiting(port string, baud int) (serial.Port, error) {
	deadline := time.Now().Add(reconnectTimeout)
	for {
		ser, err := openPortFor(port, baud)
		if err == nil || !notFound(err) || time.Now().After(deadline) {
			return ser, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// readPort reads the serial port until the time is up. If the port
// disappears because the board restarts (e.g. a Leonardo after a debug run),
// it is opened again and the input is sent again. restarted reports that,
// lost that the port was gone at the end.
func readPort(ser serial.Port, port string, baud, seconds int, input string) (text string, restarted, lost bool) {
	var out strings.Builder
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	opened := time.Now()
	sent := input == ""
	// Presence is only checked for ports the system lists (not e.g. a pty)
	listed := portPresent(port)
	nextCheck := time.Now()
	buf := make([]byte, 1024)
	for time.Now().Before(deadline) {
		if ser == nil {
			if s, err := openPortFor(port, baud); err == nil {
				ser, opened, restarted = s, time.Now(), true
				sent = input == ""
				continue
			}
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if !sent && time.Since(opened) >= serialSendDelay {
			sent = true
			io.WriteString(ser, input)
		}
		ser.SetReadTimeout(100 * time.Millisecond)
		n, err := ser.Read(buf)
		out.Write(buf[:n])
		gone := err != nil
		if !gone && listed && time.Now().After(nextCheck) {
			nextCheck = time.Now().Add(250 * time.Millisecond)
			gone = !portPresent(port)
		}
		if gone {
			ser.Close()
			ser = nil
		}
	}
	if ser == nil {
		return out.String(), restarted, true
	}
	// Linux would switch DTR and RTS off together when closing; in two steps
	// instead, for ESP32 boards whose board is not known here (see linesOff).
	// An Uno only resets when DTR goes on, so this changes nothing there.
	linesOff(ser)
	ser.Close()
	return out.String(), restarted, false
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// attachedConn reads through the reader that holds what came after the
// handshake.
type attachedConn struct {
	net.Conn
	r *bufio.Reader
}

func (a attachedConn) Read(p []byte) (int, error) { return a.r.Read(p) }

// attachSerial attaches to a running debug session like a Serial Monitor.
func attachSerial(port string) *attachedConn {
	data, err := os.ReadFile(handoff.BridgeFile(port))
	if err != nil {
		return nil
	}
	m := regexp.MustCompile(`(\d+)\s*$`).FindSubmatch(data)
	if m == nil {
		return nil
	}
	c, reader := handshake(string(m[1]))
	if c == nil {
		return nil
	}
	return &attachedConn{Conn: c, r: reader}
}

func agentSerial(argv []string) int {
	p := parseArgs(argv, []string{"--seconds", "--baud", "--port", "--send", "--sketch", "--fqbn"},
		[]string{"--no-newline", "--help", "-h"})
	if p.flags["--help"] || p.flags["-h"] || len(p.unknown) > 0 {
		if len(p.unknown) > 0 {
			fmt.Println("Unknown option: " + strings.Join(p.unknown, " "))
		}
		fmt.Println(serialUsage)
		if len(p.unknown) > 0 {
			return exitError
		}
		return exitOK
	}
	seconds := clampNumber(p.last("--seconds"), serialDefaultSeconds, serialMaxSeconds)
	baud := clampNumber(p.last("--baud"), serialDefaultBaud, 2000000)
	input := ""
	if p.has("--send") {
		input = p.last("--send")
		if !p.flags["--no-newline"] {
			input += "\n"
		}
	}
	env := loadToolEnv(p)
	port := env.port
	if fqbnArch(env.fqbn) == "esp32" {
		serialLines = false
	}
	if port == "" {
		fmt.Println("No serial port found (none or more than one board connected).")
		fmt.Println(`List the ports with "arduino-cli board list" and call ardudebug-bridge serial --port <PORT>,`)
		fmt.Println("or ask the user to connect the board.")
		return serialExitNoPort
	}

	var text string
	restarted, lost := false, false
	closeOnSignal()
	ser, err := openWaiting(port, baud)
	var pe *serial.PortError
	switch {
	case err == nil:
		text, restarted, lost = readPort(ser, port, baud, seconds, input)
	case errors.As(err, &pe) && pe.Code() == serial.PortBusy:
		// Busy may mean a debug session: then the bridge passes the output on
		conn := attachSerial(port)
		if conn == nil {
			fmt.Printf("Port %s is busy. Probably the Serial Monitor of the Arduino IDE is open,\n", port)
			fmt.Println("or a debug session is running (ArduDebug). Ask the user to close it, then try again.")
			return serialExitBusy
		}
		text = timedRead(conn, func(d time.Duration) { conn.SetReadDeadline(time.Now().Add(d)) }, seconds, input)
		conn.Close()
	case errors.As(err, &pe) && pe.Code() == serial.PermissionDenied:
		fmt.Printf("Reading %s failed: no permission. On Linux, the user has to be in the dialout group\n", port)
		fmt.Println("(sudo usermod -aG dialout $USER, then log in again).")
		return exitError
	default:
		fmt.Printf("Reading %s failed: %v\n", port, err)
		return exitError
	}

	text = cutText(strings.ReplaceAll(text, "\r\n", "\n"))
	// Opening the port does not always reset the board: the sketch keeps running
	fmt.Printf("--- Serial output of %s at %d baud, %d s. The first line may be incomplete ---\n", port, baud, seconds)
	if strings.TrimSpace(text) != "" {
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		fmt.Print(text)
		lines := 0
		for _, l := range strings.Split(text, "\n") {
			if l != "" {
				lines++
			}
		}
		fmt.Printf("--- end, %d lines ---\n", lines)
	} else {
		fmt.Printf("--- no output within %d s ---\n", seconds)
		fmt.Println("Check: Serial.begin() baud rate, Serial.print() in the code, sketch uploaded.")
		fmt.Println("After an upload the Serial Monitor of the IDE can keep the port in the background and take")
		fmt.Println("the data, even when its tab looks closed. Then ask the user to open and close the Serial Monitor once.")
	}
	if restarted {
		fmt.Println("Note: the board restarted while reading (e.g. a Leonardo after a debug run), the port was")
		fmt.Println("opened again and the input sent again. Output from before the restart may be missing.")
	}
	if lost {
		fmt.Println("Note: the port disappeared while reading and did not come back. Is the board still connected?")
	}
	if looksLikeGarbage(text) {
		fmt.Println("Note: the output is mostly unreadable. Probably the baud rate does not match Serial.begin().")
		fmt.Println("Only a debug build uploaded with ArduDebug 1.8.8-3 or older sends no readable Serial output.")
		fmt.Println("Do not interpret this output.")
	}
	return exitOK
}

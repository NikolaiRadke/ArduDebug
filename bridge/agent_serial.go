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
	"regexp"
	"strings"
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
	p := parseArgs(argv, []string{"--seconds", "--baud", "--port", "--send", "--sketch"},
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
	port := loadToolEnv(p).port
	if port == "" {
		fmt.Println("No serial port found (none or more than one board connected).")
		fmt.Println(`List the ports with "arduino-cli board list" and call ardudebug-bridge serial --port <PORT>,`)
		fmt.Println("or ask the user to connect the board.")
		return serialExitNoPort
	}

	var text string
	ser, err := serial.Open(port, &serial.Mode{BaudRate: baud})
	var pe *serial.PortError
	switch {
	case err == nil:
		text = timedRead(ser, func(d time.Duration) { ser.SetReadTimeout(d) }, seconds, input)
		ser.Close()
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
	if looksLikeGarbage(text) {
		fmt.Println("Note: the output is mostly unreadable. Probably the baud rate does not match Serial.begin().")
		fmt.Println("Only a debug build uploaded with ArduDebug 1.8.8-3 or older sends no readable Serial output.")
		fmt.Println("Do not interpret this output.")
	}
	return exitOK
}

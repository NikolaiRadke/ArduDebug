package main

// Agent command "run": lets an AI agent stop the sketch at a line and read
// variables. Works like agentuino-debug of Agentuino: it starts this bridge
// as GDB server (as the IDE does), attaches avr-gdb, sets the breakpoints,
// reports the values and lets the program run on. Everything comes from
// "arduino-cli debug --info", so nothing is maintained twice.
//
//   ardudebug-bridge run --break FILE:LINE [--break ...] [--print a,b] [--locals] [--hits N] [--seconds N]
//   ardudebug-bridge run --pause [--print a,b] [--locals] [--seconds N]

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ardudebug-bridge/handoff"
)

const (
	runDefaultSeconds = 15
	runMaxSeconds     = 60
	runDefaultHits    = 1
	runMaxHits        = 10
	runMaxBreakpoints = 8
	// The ESP32 has 2 hardware breakpoints (IBREAKA0/1), flash can't take
	// software breakpoints
	runMaxBreakpointsESP32 = 2
	bridgeTimeout          = 20 * time.Second
	// The first connection can fail while the stub syncs with GDB
	connectAttempts = 2
	// Builds go to the temp folder: sketchbooks are often synced (Dropbox, OneDrive)
	runTempDir  = "ardudebug-run"
	hashLength  = 8
	normalBuild = "normal"
	debugBuild  = "build"
	handoffWait = 3 * time.Second
	handoffPoll = 100 * time.Millisecond
	// Serial output still on its way when the program stops (USB, bridge, socket)
	serialSettle = 200 * time.Millisecond
	// A Leonardo can still be re-enumerating after the previous session
	bridgeRetryDelay = 2 * time.Second
	// Input is sent this long after the program was started; the stub buffers it until Serial.read()
	sendDelay = 500 * time.Millisecond
)

const runUsage = `Usage:
  ardudebug-bridge run --break FILE:LINE [--break ...] [--print a,b] [--locals] [--hits N] [--seconds N]
  ardudebug-bridge run --pause [--print a,b] [--locals] [--seconds N]

  --break FILE:LINE  stop at this line, e.g. --break sketch.ino:25 (at most 8)
  --print a,b        print these variables or expressions at each stop
  --locals           print all local variables at each stop
  --hits N           stop up to N times at the breakpoints (default 1, at most 10)
  --seconds N        wait at most N seconds (default 15, at most 60)
  --pause            let the program run for --seconds, then stop and show where it is
  --send TEXT        send TEXT and a newline to the sketch once the run started (for Serial.read())
  --no-newline       send TEXT without the newline (for sketches that read single characters)
  --upload           compile and upload the debug build first (only after the user agreed)
  --restore          upload the normal build again (only if the user asks for it)

  --sketch DIR       sketch folder (default: the current folder)
  --fqbn FQBN        board, e.g. arduino:avr:uno (default: default_fqbn in sketch.yaml)
  --port PORT        serial port (default: default_port in sketch.yaml, or the only connected Arduino)
  --cli PATH         arduino-cli (default: from PATH, otherwise the one of the Arduino IDE)
  --cli-config FILE  configuration file for arduino-cli

Exit codes: 0 ok, 1 error, 2 debugging not available, 3 no debug build of this sketch on the board, 4 port problem.`

// runError carries a kind for the exit code.
type runError struct {
	kind string // "port", "nodebug", ""
	msg  string
}

func (e *runError) Error() string { return e.msg }

// debugInfo: the parts of "arduino-cli debug --info --format json" used here.
type debugInfo struct {
	Executable          string `json:"executable"`
	ToolchainPath       string `json:"toolchain_path"`
	ToolchainPrefix     string `json:"toolchain_prefix"`
	ServerPath          string `json:"server_path"`
	ServerConfiguration struct {
		Scripts []string `json:"scripts"`
	} `json:"server_configuration"`
	CustomConfigs map[string]json.RawMessage `json:"custom_configs"`
}

type cortexConfig struct {
	ServerArgs             []string `json:"serverArgs"`
	OverrideLaunchCommands []string `json:"overrideLaunchCommands"`
}

// cortex returns the cortex-debug part of custom_configs (an object, or a
// JSON string in some arduino-cli versions).
func (d *debugInfo) cortex() cortexConfig {
	var c cortexConfig
	raw, ok := d.CustomConfigs["cortex-debug"]
	if !ok {
		return c
	}
	if json.Unmarshal(raw, &c) == nil {
		return c
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		json.Unmarshal([]byte(s), &c)
	}
	return c
}

type runOptions struct {
	breaks  []string
	prints  []string
	locals  bool
	hits    int
	seconds int
	pause   bool
	send    string
	hasSend bool
	newline bool
}

func agentRun(argv []string) int {
	p := parseArgs(argv,
		[]string{"--break", "--print", "--hits", "--seconds", "--send", "--sketch", "--fqbn", "--port", "--cli", "--cli-config"},
		[]string{"--locals", "--pause", "--upload", "--restore", "--no-newline", "--help", "-h"})
	if p.flags["--help"] || p.flags["-h"] || len(p.unknown) > 0 {
		if len(p.unknown) > 0 {
			fmt.Println("Unknown option: " + strings.Join(p.unknown, " "))
		}
		fmt.Println(runUsage)
		if len(p.unknown) > 0 {
			return exitError
		}
		return exitOK
	}
	opts := runOptions{
		breaks:  p.values["--break"],
		locals:  p.flags["--locals"],
		hits:    clampNumber(p.last("--hits"), runDefaultHits, runMaxHits),
		seconds: clampNumber(p.last("--seconds"), runDefaultSeconds, runMaxSeconds),
		pause:   p.flags["--pause"],
		send:    p.last("--send"),
		hasSend: p.has("--send"),
		newline: !p.flags["--no-newline"],
	}
	for _, list := range p.values["--print"] {
		for _, s := range strings.Split(list, ",") {
			if s = strings.TrimSpace(s); s != "" {
				opts.prints = append(opts.prints, s)
			}
		}
	}

	// Ctrl+C or the agent ending the call: stop bridge and GDB, the board runs on
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		children.stopAll()
		os.Exit(exitError)
	}()

	env := loadToolEnv(p)
	sketchName := filepath.Base(env.sketch)
	if !isSketch(env.sketch) {
		fmt.Printf("Not a sketch folder: %s\n", env.sketch)
		fmt.Println("Run the command in the sketch folder or pass --sketch DIR.")
		return exitError
	}
	if env.port == "" {
		fmt.Println("No serial port found (none or more than one board connected).")
		fmt.Println(`List the ports with "arduino-cli board list" and pass --port PORT, or ask the user to connect the board.`)
		return exitPort
	}
	sum := sha1.Sum([]byte(env.sketch))
	debugDir := filepath.Join(os.TempDir(), runTempDir, sketchName+"-"+hex.EncodeToString(sum[:])[:hashLength])

	// Back to the normal sketch
	if p.flags["--restore"] {
		if env.fqbn == "" {
			fmt.Println("No board known. Pass --fqbn, e.g. --fqbn arduino:avr:uno.")
			return exitError
		}
		if msg := buildSketch(env, env.fqbn, filepath.Join(debugDir, normalBuild), false, true); msg != "" {
			fmt.Println(msg)
			return exitError
		}
		fmt.Println("The normal build is on the board again.")
		return exitOK
	}

	debugFqbn := toDebugFqbn(env.fqbn)
	if debugFqbn == "" {
		board := env.fqbn
		if board == "" {
			board = "none (pass --fqbn, e.g. --fqbn arduino:avr:uno)"
		}
		fmt.Printf("Debugging needs an AVR board (Uno, Nano, Leonardo, Mega …) or the ESP32 Dev Module. Selected board: %s.\n", board)
		return exitNotAvailable
	}
	arch := fqbnArch(debugFqbn)
	installed, cliMissing := ardudebugInstalled(env, arch)
	if cliMissing != "" {
		fmt.Printf("arduino-cli could not be started (%s): %s\n", env.cli, cliMissing)
		fmt.Println("Neither arduino-cli in PATH nor an Arduino IDE at its usual place was found. Ask the user")
		fmt.Println("where the Arduino IDE is installed and pass --cli with its resources/app/lib/backend/resources/arduino-cli.")
		return exitNotAvailable
	}
	if !installed {
		name := "ArduDebug AVR Boards"
		if arch == "esp32" {
			name = "ArduDebug ESP32 Boards (needs esp32 by Espressif)"
		}
		fmt.Printf("The board package %s is not installed. See https://github.com/NikolaiRadke/ArduDebug\n", name)
		return exitNotAvailable
	}
	if !opts.pause && len(opts.breaks) == 0 {
		fmt.Println("Give at least one --break FILE:LINE, or --pause.")
		return exitError
	}
	maxBreaks := runMaxBreakpoints
	if arch == "esp32" {
		maxBreaks = runMaxBreakpointsESP32
	}
	if len(opts.breaks) > maxBreaks {
		fmt.Printf("At most %d breakpoints at a time.\n", maxBreaks)
		return exitError
	}

	buildPath := filepath.Join(debugDir, debugBuild)
	if msg := buildSketch(env, debugFqbn, buildPath, true, p.flags["--upload"]); msg != "" {
		fmt.Println(msg)
		return exitError
	}
	if p.flags["--upload"] {
		fmt.Println("Debug build uploaded.")
	}

	r := runCli(env, "debug", "--info", "--format", "json", "-b", debugFqbn, "--build-path", buildPath, "-p", env.port, env.sketch)
	if r.code != 0 {
		fmt.Printf("No debug information: %s\n", cliError(r))
		return exitError
	}
	var info debugInfo
	if err := json.Unmarshal([]byte(r.stdout), &info); err != nil {
		fmt.Printf("No debug information: %v\n", err)
		return exitError
	}

	report, err := debugRun(&info, opts, env.port)
	if err != nil {
		var re *runError
		errors.As(err, &re)
		switch {
		case re != nil && re.kind == "nodebug":
			fmt.Println("The board does not run a debug build. Ask the user whether to upload one,")
			fmt.Println("then call ardudebug-bridge run again with --upload.")
			return exitNoDebugBuild
		case re != nil && re.kind == "mismatch":
			fmt.Println("The program on the board is not this sketch (another sketch, or another board on this port).")
			fmt.Println("Ask the user whether to upload the debug build, then call ardudebug-bridge run again with --upload.")
			return exitNoDebugBuild
		case re != nil && re.kind == "port":
			fmt.Println(re.msg)
			fmt.Println("Ask the user to close the Serial Monitor or a running debug session in the IDE.")
			return exitPort
		}
		fmt.Printf("Debugging failed: %v\n", err)
		return exitError
	}
	fmt.Printf("--- ArduDebug run of %s on %s ---\n", sketchName, env.port)
	for _, line := range report {
		fmt.Println(line)
	}
	fmt.Println("--- breakpoints removed, the board restarts and runs the debug build without debugger ---")
	return exitOK
}

// buildSketch compiles (and optionally uploads) a build; returns an error text or "".
func buildSketch(env toolEnv, fqbn, buildPath string, debug, upload bool) string {
	args := []string{"compile", "-b", fqbn, "--build-path", buildPath}
	if debug {
		args = append(args, "--optimize-for-debug")
	}
	if r := runCli(env, append(args, env.sketch)...); r.code != 0 {
		return "Compiling failed:\n" + cliError(r)
	}
	if !upload {
		return ""
	}
	if r := runCli(env, "upload", "-b", fqbn, "-p", env.port, "--input-dir", buildPath, env.sketch); r.code != 0 {
		return "Upload failed:\n" + cliError(r)
	}
	return ""
}

// ardudebugInstalled: is the ArduDebug board package installed? cliMissing
// holds the error if arduino-cli could not be started.
func ardudebugInstalled(env toolEnv, arch string) (installed bool, cliMissing string) {
	r := runCli(env, "core", "list", "--format", "json")
	if r.notRun {
		return false, strings.TrimSpace(r.stderr)
	}
	if r.code != 0 {
		return false, ""
	}
	id := debugVendor + ":" + arch
	var platforms []struct {
		ID string `json:"id"`
	}
	// arduino-cli 1.x: {"platforms": [...]}, older versions: [...]
	var wrapped struct {
		Platforms *[]struct {
			ID string `json:"id"`
		} `json:"platforms"`
	}
	if json.Unmarshal([]byte(r.stdout), &wrapped) == nil && wrapped.Platforms != nil {
		platforms = *wrapped.Platforms
	} else if json.Unmarshal([]byte(r.stdout), &platforms) != nil {
		return strings.Contains(r.stdout, `"`+id+`"`), ""
	}
	for _, pl := range platforms {
		if pl.ID == id {
			return true, ""
		}
	}
	return false, ""
}

// freePort finds a free TCP port for the GDB connection.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

var bridgeStatus = regexp.MustCompile(`^(Info |Warn |Error|Debug)\s*:`)

// startBridge starts the bridge as GDB server, with the arguments the IDE
// would pass, and waits until it accepts GDB. The sketch's Serial output that
// it prints goes to serial.
func startBridge(info *debugInfo, gdbPort int, serial *collector) (*child, error) {
	args := []string{"-c", fmt.Sprintf("gdb_port %d", gdbPort)}
	for _, s := range info.ServerConfiguration.Scripts {
		args = append(args, "-f", s)
	}
	args = append(args, info.cortex().ServerArgs...)
	path := info.ServerPath
	if path == "" {
		path, _ = os.Executable()
	}
	proc, err := startChild(exec.Command(path, args...), true)
	if err != nil {
		return nil, err
	}

	result := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(proc.out)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		reported, listening := false, false
		warning := ""
		report := func(err error) {
			if !reported {
				reported = true
				result <- err
			}
		}
		for sc.Scan() {
			line := strings.TrimRight(sc.Text(), "\r")
			if !bridgeStatus.MatchString(line) {
				if listening {
					serial.add(line + "\n")
				}
				continue
			}
			lower := strings.ToLower(line)
			switch {
			case strings.HasPrefix(line, "Error"):
				msg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, "Error")), ":"))
				kind := ""
				if strings.Contains(lower, "does not match") {
					kind = "mismatch"
				} else if strings.Contains(lower, "busy") || strings.Contains(lower, "permission") || strings.Contains(lower, "denied") {
					kind = "port"
				}
				report(&runError{kind: kind, msg: msg})
			case strings.Contains(lower, "no answer from the board"):
				warning = line
			case strings.Contains(lower, "listening on port") && !reported:
				if warning != "" {
					report(&runError{kind: "nodebug", msg: warning})
				} else {
					listening = true
					report(nil)
				}
			}
		}
		report(errors.New("the bridge stopped"))
	}()

	timer := time.NewTimer(bridgeTimeout)
	defer timer.Stop()
	select {
	case err := <-result:
		if err != nil {
			proc.stop()
			return nil, err
		}
		return proc, nil
	case <-timer.C:
		proc.stop()
		return nil, errors.New("the bridge did not start")
	}
}

// attachToBridge attaches to the running bridge like a Serial Monitor. While
// a monitor is attached (e.g. the IDE's), the bridge sends the Serial output
// only to monitors, not to its stdout. Attaching gets the output in any case.
// Returns nil if the bridge offers no connection.
func attachToBridge(port string, serial *collector) net.Conn {
	file := handoff.BridgeFile(port)
	digits := regexp.MustCompile(`(\d+)\s*$`)
	for deadline := time.Now().Add(handoffWait); time.Now().Before(deadline); time.Sleep(handoffPoll) {
		// The file may not be written yet, or may be left over from an earlier session
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		m := digits.FindSubmatch(data)
		if m == nil {
			continue
		}
		if c := sendAttach(string(m[1]), serial); c != nil {
			return c
		}
	}
	return nil
}

// handshake connects to the bridge's handoff port and sends ATTACH. The
// reader holds what came after the answer.
func handshake(tcpPort string) (net.Conn, *bufio.Reader) {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+tcpPort, time.Second)
	if err != nil {
		return nil, nil
	}
	c.SetDeadline(time.Now().Add(handoffWait))
	if _, err := io.WriteString(c, handoff.Attach); err != nil {
		c.Close()
		return nil, nil
	}
	reader := bufio.NewReader(c)
	answer, err := reader.ReadString('\n')
	if err != nil || answer != handoff.OK {
		c.Close()
		return nil, nil
	}
	c.SetDeadline(time.Time{})
	return c, reader
}

// sendAttach attaches and collects the Serial output in serial.
func sendAttach(tcpPort string, serial *collector) net.Conn {
	c, reader := handshake(tcpPort)
	if c == nil {
		return nil
	}
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := reader.Read(buf)
			if n > 0 {
				serial.add(string(buf[:n]))
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

// debugRun: bridge, GDB, breakpoints or pause, report.
func debugRun(info *debugInfo, opts runOptions, port string) ([]string, error) {
	serial := &collector{}
	gdbPort, err := freePort()
	if err != nil {
		return nil, err
	}
	bridge, err := startBridge(info, gdbPort, serial)
	var re *runError
	if err != nil && errors.As(err, &re) && re.kind == "nodebug" {
		// "No answer" right after a session can be a board that is still restarting
		time.Sleep(bridgeRetryDelay)
		if gdbPort, err = freePort(); err != nil {
			return nil, err
		}
		bridge, err = startBridge(info, gdbPort, serial)
	}
	if err != nil {
		return nil, err
	}
	defer bridge.stop()

	// The program waits for GDB, so no Serial output is lost before attaching
	monitor := attachToBridge(port, serial)
	if monitor != nil {
		defer monitor.Close()
	}
	if opts.hasSend && monitor == nil {
		return nil, errors.New("--send needs a connection to the bridge, which did not answer")
	}

	prefix := info.ToolchainPrefix
	if !strings.HasSuffix(prefix, "-") {
		prefix += "-"
	}
	gdbName := prefix + "gdb"
	if exeSuffix() != "" {
		gdbName += exeSuffix()
	}
	gdb, err := startGDB(filepath.Join(info.ToolchainPath, gdbName), info.Executable, serial)
	if err != nil {
		return nil, fmt.Errorf("cannot start GDB: %v", err)
	}
	defer gdb.stop()

	sent := false
	// Input goes through the handoff connection, once, after the first continue
	sendInput := func() {
		if !opts.hasSend || sent {
			return
		}
		sent = true
		text := opts.send
		if opts.newline {
			text += "\n"
		}
		go func() {
			time.Sleep(sendDelay)
			io.WriteString(monitor, text)
		}()
	}

	// Without async mode GDB accepts no command (interrupt) while the program runs
	if _, err := gdb.send("-gdb-set mi-async on"); err != nil {
		return nil, err
	}
	var connected miResult
	for attempt := 1; attempt <= connectAttempts; attempt++ {
		if connected, err = gdb.send(fmt.Sprintf("-target-select remote localhost:%d", gdbPort)); err != nil {
			return nil, err
		}
		if connected.status != "error" {
			break
		}
	}
	if connected.status == "error" {
		msg, _ := miField(connected.body, "msg")
		return nil, fmt.Errorf("GDB could not connect: %s", msg)
	}
	gdb.clearStops()

	// Launch commands from platform.txt, e.g. "skip -gfi */cores/arduino/*"
	for _, command := range info.cortex().OverrideLaunchCommands {
		if !strings.HasPrefix(strings.TrimSpace(command), "echo") {
			if _, err := gdb.console(command); err != nil {
				return nil, err
			}
		}
	}

	var report []string
	for _, location := range opts.breaks {
		r, err := gdb.send("-break-insert " + location)
		if err != nil {
			return nil, err
		}
		if r.status == "error" {
			msg, _ := miField(r.body, "msg")
			report = append(report, fmt.Sprintf("Breakpoint %s not set: %s", location, msg))
		}
	}

	runTime := time.Duration(opts.seconds) * time.Second
	deadline := time.Now().Add(runTime)
	if opts.pause {
		running, err := gdb.send("-exec-continue")
		if err != nil {
			return nil, err
		}
		sendInput()
		time.Sleep(runTime)
		if _, err := gdb.send("-exec-interrupt"); err != nil {
			return nil, err
		}
		if stop := gdb.waitForStop(running, gdbCommandTimeout); stop != "" {
			lines := describeStop(gdb, stop, opts.prints, opts.locals)
			lines[0] = fmt.Sprintf("Paused after %d s at %s", opts.seconds, lines[0])
			report = append(report, lines...)
		} else {
			report = append(report, "The program did not pause.")
		}
	} else {
		for hit := 1; hit <= opts.hits; hit++ {
			running, err := gdb.send("-exec-continue")
			if err != nil {
				return nil, err
			}
			sendInput()
			stop := gdb.waitForStop(running, max(time.Until(deadline), 0))
			if stop == "" {
				if _, err := gdb.send("-exec-interrupt"); err != nil {
					return nil, err
				}
				where := "?"
				if paused := gdb.waitForStop(running, gdbCommandTimeout); paused != "" {
					where = describeStop(gdb, paused, nil, false)[0]
				}
				first := "No breakpoint"
				if hit > 1 {
					first = "No further breakpoint"
				}
				report = append(report, fmt.Sprintf("%s reached within %d s. The program was at %s.", first, opts.seconds, where))
				break
			}
			lines := describeStop(gdb, stop, opts.prints, opts.locals)
			report = append(report, "Hit "+strconv.Itoa(hit)+" at "+lines[0])
			report = append(report, lines[1:]...)
		}
	}

	// Keep only the output up to the stop: after detaching, the program runs on and
	// the amount read until the bridge stops would be random
	time.Sleep(serialSettle)
	output := serial.text()

	// Leave the board running without breakpoints
	gdb.send("-break-delete")
	gdb.send("-target-detach")
	gdb.send("-gdb-exit")

	// GDB delivers target output in pieces, the bridge in whole lines
	output = cutText(strings.TrimSpace(strings.ReplaceAll(output, "\r\n", "\n")))
	if output != "" {
		report = append(report, "Serial output up to the stop:\n"+output)
	} else {
		report = append(report, "No Serial output up to the stop.")
	}
	return report, nil
}

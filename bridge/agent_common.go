package main

// Shared parts of the agent commands "run" and "serial": arguments,
// arduino-cli, board and port, child processes. They work like the tools of
// Agentuino (agentuino-debug, agentuino-serial), so that an agent in Claude
// Code, Codex and others can use the debugger without Node or Python.
// Messages are in English: they are read by the agent, not by the user.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.bug.st/serial/enumerator"
)

const bridgeUsage = `ardudebug-bridge: debugger bridge of the ArduDebug board package.

Commands for AI agents and the command line:
  ardudebug-bridge run ...     stop the sketch at a line and read variables (run --help)
  ardudebug-bridge serial ...  read the Serial output for a fixed time (serial --help)

Called with other arguments, it is the GDB server for the Arduino IDE and VS
Code: it opens the board's serial port and waits for GDB. Do not start it like
that by hand.`

// Exit codes, as in Agentuino's agentuino-debug.
const (
	exitOK           = 0
	exitError        = 1
	exitNotAvailable = 2
	exitNoDebugBuild = 3
	exitPort         = 4
)

const (
	cliTimeout    = 5 * time.Minute
	cliErrorLines = 15
	// Long output keeps its start and its end
	keepHeadChars = 4000
	keepTailChars = 12000
	debugVendor   = "ardudebug"
	// How long a stopped child may take to end
	childStopWait = 2 * time.Second
)

// parsedArgs: options of a command line like "--key value" or "--key=value".
type parsedArgs struct {
	values  map[string][]string
	flags   map[string]bool
	unknown []string
}

func (p parsedArgs) last(key string) string {
	v := p.values[key]
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}

func (p parsedArgs) has(key string) bool {
	_, ok := p.values[key]
	return ok
}

// parseArgs splits argv into options with a value, flags and unknown ones.
func parseArgs(argv []string, valued, flags []string) parsedArgs {
	p := parsedArgs{values: map[string][]string{}, flags: map[string]bool{}}
	isIn := func(list []string, s string) bool {
		for _, x := range list {
			if x == s {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(argv); i++ {
		key, inline, hasInline := strings.Cut(argv[i], "=")
		switch {
		case isIn(valued, key):
			value := inline
			if !hasInline {
				if i+1 < len(argv) {
					i++
					value = argv[i]
				} else {
					value = ""
				}
			}
			p.values[key] = append(p.values[key], value)
		case isIn(flags, key):
			p.flags[key] = true
		default:
			p.unknown = append(p.unknown, key)
		}
	}
	return p
}

// clampNumber reads a number between 1 and max, def if missing or invalid.
func clampNumber(s string, def, max int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n == 0 {
		n = def
	}
	if n < 1 {
		n = 1
	}
	if n > max {
		n = max
	}
	return n
}

// toolEnv: arduino-cli, sketch folder, board and port of a call.
type toolEnv struct {
	cli       string
	cliConfig string
	sketch    string
	fqbn      string
	port      string
}

var (
	yamlFQBN = regexp.MustCompile(`(?m)^default_fqbn:\s*["']?([^"'\s]+)`)
	yamlPort = regexp.MustCompile(`(?m)^default_port:\s*["']?([^"'\s]+)`)
)

// loadToolEnv takes the settings from the options. Board and port fall back
// to sketch.yaml (as set by "arduino-cli board attach"), the port also to the
// only connected Arduino.
func loadToolEnv(p parsedArgs) toolEnv {
	env := toolEnv{cli: p.last("--cli"), cliConfig: p.last("--cli-config"), fqbn: p.last("--fqbn"), port: p.last("--port")}
	if env.cli == "" {
		env.cli, env.cliConfig = findCli(env.cliConfig)
	}
	env.sketch = p.last("--sketch")
	if env.sketch == "" {
		env.sketch, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(env.sketch); err == nil {
		env.sketch = abs
	}
	if data, err := os.ReadFile(filepath.Join(env.sketch, "sketch.yaml")); err == nil {
		if m := yamlFQBN.FindSubmatch(data); m != nil && env.fqbn == "" {
			env.fqbn = string(m[1])
		}
		if m := yamlPort.FindSubmatch(data); m != nil && env.port == "" {
			env.port = string(m[1])
		}
	}
	if env.port == "" {
		env.port = detectPort()
	}
	return env
}

// findCli returns arduino-cli from PATH, otherwise the one of the Arduino IDE
// at its usual places, with the IDE's configuration (unless one was given).
// "arduino-cli" if there is none, so that the error names it.
func findCli(config string) (string, string) {
	if path, err := exec.LookPath("arduino-cli"); err == nil {
		return path, config
	}
	home, _ := os.UserHomeDir()
	inIDE := filepath.Join("resources", "app", "lib", "backend", "resources", "arduino-cli"+exeSuffix())
	var dirs []string
	switch runtime.GOOS {
	case "windows":
		dirs = []string{
			filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Arduino IDE"),
			filepath.Join(os.Getenv("ProgramFiles"), "Arduino IDE"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "Arduino IDE"),
		}
	case "darwin":
		inIDE = filepath.Join("Contents", "Resources", "app", "lib", "backend", "resources", "arduino-cli")
		dirs = []string{"/Applications/Arduino IDE.app", filepath.Join(home, "Applications", "Arduino IDE.app")}
	default:
		dirs = []string{"/usr/share/arduino", "/usr/share/arduino-ide", "/opt/arduino-ide", "/opt/Arduino IDE",
			"/usr/lib/arduino-ide", filepath.Join(home, "arduino-ide")}
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, inIDE)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			if ideConfig := filepath.Join(home, ".arduinoIDE", "arduino-cli.yaml"); config == "" {
				if _, err := os.Stat(ideConfig); err == nil {
					config = ideConfig
				}
			}
			return path, config
		}
	}
	return "arduino-cli", config
}

// isSketch: is there a <folder>.ino in the folder?
func isSketch(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, filepath.Base(dir)+".ino"))
	return err == nil
}

// detectPort returns the port of the only connected Arduino, "" if there is
// none or more than one.
func detectPort() string {
	ports, err := enumerator.GetDetailedPortsList()
	if err != nil {
		return ""
	}
	found := ""
	for _, p := range ports {
		for _, vid := range knownVIDs {
			if p.IsUSB && strings.EqualFold(p.VID, vid) {
				if found != "" && found != p.Name {
					return ""
				}
				found = p.Name
			}
		}
	}
	return found
}

// toDebugFqbn: FQBN of the ArduDebug variant of a board, "" if there is none.
//
//	AVR: with LTO off (needed for debugging), e.g. arduino:avr:nano:cpu=atmega328
//	     becomes ardudebug:avr:nano:cpu=atmega328,lto=off.
//	ESP32: the ESP32 Dev Module (esp32:esp32:esp32) becomes
//	     ardudebug:esp32:esp32dev, keeping the menu options that board has.
func toDebugFqbn(fqbn string) string {
	parts := strings.SplitN(fqbn, ":", 4)
	if len(parts) < 3 || parts[2] == "" {
		return ""
	}
	var opts []string
	if len(parts) == 4 {
		opts = strings.Split(parts[3], ",")
	}
	switch {
	case (parts[0] == "arduino" || parts[0] == debugVendor) && parts[1] == "avr":
		var list []string
		for _, o := range opts {
			if o != "" && !strings.HasPrefix(o, "lto=") {
				list = append(list, o)
			}
		}
		list = append(list, "lto=off")
		return debugVendor + ":avr:" + parts[2] + ":" + strings.Join(list, ",")
	case parts[1] == "esp32" && (parts[0] == debugVendor || parts[0] == "esp32" && parts[2] == "esp32"):
		board := parts[2]
		if parts[0] == "esp32" {
			board = "esp32dev"
		}
		var list []string
		for _, o := range opts {
			key, value, _ := strings.Cut(o, "=")
			if esp32Menus[key] && !(key == "PartitionScheme" &&
				(strings.HasPrefix(value, "rainmaker") || strings.HasPrefix(value, "zigbee"))) {
				list = append(list, o)
			}
		}
		if len(list) == 0 {
			return debugVendor + ":esp32:" + board
		}
		return debugVendor + ":esp32:" + board + ":" + strings.Join(list, ",")
	}
	return ""
}

// esp32Menus: the menus of ardudebug:esp32:esp32dev (core/esp32/boards.txt).
// The esp32 package has more (JTAG adapter, Zigbee, Arduino Runs On); an
// unknown option would make arduino-cli refuse the FQBN.
var esp32Menus = map[string]bool{"PSRAM": true, "PartitionScheme": true, "CPUFreq": true,
	"FlashMode": true, "FlashFreq": true, "FlashSize": true, "UploadSpeed": true,
	"EventsCore": true, "DebugLevel": true, "EraseFlash": true}

// fqbnArch: the architecture of an FQBN (avr, esp32 …).
func fqbnArch(fqbn string) string {
	parts := strings.SplitN(fqbn, ":", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

type cliResult struct {
	code   int
	stdout string
	stderr string
	notRun bool // arduino-cli could not be started at all
}

// runCli runs arduino-cli and collects its output.
func runCli(env toolEnv, args ...string) cliResult {
	if env.cliConfig != "" {
		args = append(args, "--config-file", env.cliConfig)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, env.cli, args...)
	cmd.Env = append(os.Environ(), "ARDUINO_UPDATER_ENABLE_NOTIFICATION=false")
	hideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := cliResult{stdout: stdout.String(), stderr: stderr.String()}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			r.code = ee.ExitCode()
		} else {
			r.code = 1
			r.notRun = true
			if r.stderr == "" {
				r.stderr = err.Error()
			}
		}
		if r.code == 0 {
			r.code = 1
		}
	}
	return r
}

// cliError: the last lines of a failed arduino-cli call.
func cliError(r cliResult) string {
	text := r.stderr
	if strings.TrimSpace(text) == "" {
		text = r.stdout
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > cliErrorLines {
		lines = lines[len(lines)-cliErrorLines:]
	}
	return strings.Join(lines, "\n")
}

// cutText shortens long output, keeping start and end.
func cutText(text string) string {
	if utf8.RuneCountInString(text) <= keepHeadChars+keepTailChars {
		return text
	}
	r := []rune(text)
	skipped := len(r) - keepHeadChars - keepTailChars
	return string(r[:keepHeadChars]) + "\n… (" + strconv.Itoa(skipped) + " characters cut) …\n" + string(r[len(r)-keepTailChars:])
}

// baseName of a path from any system (GDB reports Windows paths with \).
func baseName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// collector gathers the sketch's Serial output from several sources.
type collector struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (c *collector) add(s string) {
	c.mu.Lock()
	c.buf.WriteString(s)
	c.mu.Unlock()
}

func (c *collector) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// child: a started process whose output (stdout and stderr together) can be
// read from out, also after it has ended.
type child struct {
	cmd    *exec.Cmd
	out    *os.File
	exited chan struct{}
}

// startChild starts cmd. With output, stdout and stderr go to out,
// otherwise only stdout does.
func startChild(cmd *exec.Cmd, withStderr bool) (*child, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = w
	if withStderr {
		cmd.Stderr = w
	}
	prepareChild(cmd)
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	w.Close()
	c := &child{cmd: cmd, out: r, exited: make(chan struct{})}
	go func() {
		cmd.Wait()
		close(c.exited)
	}()
	children.add(c)
	return c, nil
}

// stop ends the process and waits a moment for it, so that the serial port
// is free again when the command returns.
func (c *child) stop() {
	if c == nil {
		return
	}
	select {
	case <-c.exited:
		return
	default:
	}
	stopProcess(c.cmd)
	select {
	case <-c.exited:
	case <-time.After(childStopWait):
	}
}

// childList: all started children, to end them on Ctrl+C.
type childList struct {
	mu   sync.Mutex
	list []*child
}

var children = &childList{}

func (l *childList) add(c *child) {
	l.mu.Lock()
	l.list = append(l.list, c)
	l.mu.Unlock()
}

func (l *childList) stopAll() {
	l.mu.Lock()
	list := append([]*child(nil), l.list...)
	l.mu.Unlock()
	for _, c := range list {
		c.stop()
	}
}

---
name: ardudebug
description: Debug Arduino sketches on AVR boards (Uno, Nano, Leonardo, Mega) and the classic ESP32 with ArduDebug. Use it to check what a sketch really does on the board: read the Serial output, stop at a line and read variables, without extra hardware. Needs arduino-cli and the ArduDebug board package.
---

# ArduDebug: see what the sketch does on the board

Compiling only shows that the code builds. To check that it works, watch the
board: read its Serial output, or stop the sketch at a line and read the
variables. Both tools are part of the ArduDebug board package, in the program
`ardudebug-bridge`. They need no Node, no Python and no extra hardware.

## Find the tools

1. `arduino-cli version` must work. If it is not in PATH, use the one of the
   Arduino IDE for the commands below:
   `resources/app/lib/backend/resources/arduino-cli` in the IDE's folder
   (Windows: `%LOCALAPPDATA%\Programs\Arduino IDE` or `%ProgramFiles%\Arduino IDE`,
   `arduino-cli.exe`). The bridge finds it there by itself. Without either,
   ask the user to install the Arduino IDE or arduino-cli.
2. `arduino-cli core list` must show `ardudebug:avr` (version 1.8.8-6 or newer),
   for the ESP32 `ardudebug:esp32` (1.8.8-8 or newer) and `esp32:esp32`.
   If it is missing, ask the user before installing it (ESP32: `ardudebug:esp32`):
   ```
   arduino-cli config add board_manager.additional_urls https://raw.githubusercontent.com/NikolaiRadke/ArduDebug/main/package_ardudebug_index.json
   arduino-cli core update-index
   arduino-cli core install ardudebug:avr
   ```
3. The bridge lies in the data folder of arduino-cli
   (`arduino-cli config get directories.data`), at
   `packages/ardudebug/tools/ardudebug-bridge/<version>/ardudebug-bridge`
   (`ardudebug-bridge.exe` on Windows). Take the newest version. The usual
   data folders are `~/.arduino15` (Linux), `~/Library/Arduino15` (macOS) and
   `%LOCALAPPDATA%\Arduino15` (Windows).

Below, BRIDGE stands for this path.

## Board and port

`arduino-cli board list` shows the connected boards. Pass `--fqbn` (e.g.
`arduino:avr:uno`, `arduino:avr:nano:cpu=atmega328old`, `esp32:esp32:esp32` for
the ESP32 Dev Module; the ESP32 allows only 2 breakpoints at a time) and `--port` with
every call, or once `arduino-cli board attach -b FQBN -p PORT` in the sketch
folder (writes `sketch.yaml`, ask the user first). With only one Arduino
connected the port is found by itself. Run the tools in the sketch folder or
pass `--sketch DIR`.

## Read the Serial output

```
BRIDGE serial --seconds 10 --baud 9600 [--send TEXT [--no-newline]]
```

Reads for a fixed time, then returns. Use the baud rate from `Serial.begin()`.
`--send` types a line for `Serial.read()`. Works with normal and debug builds,
also while a debug session runs.

## Stop at a line and read variables

```
BRIDGE run --break sketch.ino:25 [--break ...] --print a,b [--locals] [--hits N] [--seconds N]
BRIDGE run --pause --seconds 5 [--print a,b] [--locals]
```

* `--break FILE:LINE` stops at a line with code (at most 8). Line numbers as in the file.
* `--print` evaluates variables or expressions (`counter`, `buf[2]`, `x * 2`) at each stop.
* `--locals` lists all local variables, `--hits N` stops up to N times (at most 10).
* `--pause` lets the sketch run for `--seconds`, then shows where it is (finds hangs).
* `--send TEXT` types input for `Serial.read()` once the sketch runs.

The report shows each stop (`Hit 1 at sketch.ino:25 in loop()`), the values
and the Serial output up to the stop. Afterwards the breakpoints are removed
and the sketch runs on.

Debugging needs a debug build on the board. The command compiles it itself.
Exit code 3 means the board does not run the debug build of this sketch (a
normal build, another sketch, or another board on this port): ask the user
whether to upload the debug build, then call again with `--upload`. The debug build
behaves like the normal one when no debugger is attached, so it may stay.
`BRIDGE run --restore` uploads the normal build again; only use it if the
user asks for it.

## Rules

* Call BRIDGE only with `run` or `serial` as first argument (or `--help`).
  With other arguments it starts as GDB server for the IDE, opens the port and
  waits. An older bridge without these commands behaves like that even with
  `run` or `serial`, so check the package version first.
* Never use `--upload` or `--restore` without the user's agreement: uploading
  replaces the program on the board.
* Form a guess first, then set one or two breakpoints that confirm or refute
  it. Prefer a few targeted runs over many broad ones.
* A value shown as `<optimized out>` is not available at this line: move the
  breakpoint, or read the variable where it is used.
* For a `String`, print `name.buffer` and `name.len`. The whole object also
  shows static constants of the class with wrong values; ignore them.
* While the sketch is stopped, time stands still for it: `millis()` does not
  advance and timing sensitive code (servos, LED strips, protocols) behaves
  differently than in normal operation.
* On an error about a busy port, ask the user to close the Serial Monitor or a
  running debug session in the IDE.

## Exit codes

| Code | `run` | `serial` |
|------|-------|----------|
| 0 | ok | ok |
| 1 | error (message says which) | error |
| 2 | debugging not available (no supported board, package missing) | port busy |
| 3 | no debug build of this sketch on the board | no port found |
| 4 | port problem (none found, busy) | |

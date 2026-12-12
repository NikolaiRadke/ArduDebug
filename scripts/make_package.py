#!/usr/bin/env python3
# Builds a new release of the ArduDebug board package for the Arduino boards
# manager and updates package_ardudebug_index.json in the repository.
# For development only, end users don't need Python.
#
#   1. Set VERSION.
#   2. python3 scripts/make_package.py
#   3. Create the GitHub release V<VERSION> and attach all files the script
#      lists at the end (core, bridge, monitor and avr-gdb for all systems).
#   4. Only then commit and push package_ardudebug_index.json.
#
# Every release is complete: AVR core, ESP32 core, bridge, monitor and avr-gdb,
# all with the same version.
# Older versions stay in the index, so users can go back in the boards manager.
import hashlib, json, shutil, tarfile
from pathlib import Path

VERSION = "1.8.8-8"

ROOT = Path(__file__).resolve().parent.parent
SRC = ROOT / "core" / "avr"
SRC_ESP32 = ROOT / "core" / "esp32"
TOOLS = ROOT / "tools"              # ready built programs per system: tools/<tag>/
DUMMY = ROOT / "bridge" / "dummy.cfg"
OUT = ROOT / "dist"
INDEX = ROOT / "package_ardudebug_index.json"
REPO_URL = "https://github.com/NikolaiRadke/ArduDebug"
NAME = "ArduDebug AVR Boards"
NAME_ESP32 = "ArduDebug ESP32 Boards"

# Per system: host in the index, folder in tools/ and file name suffix, file extension
HOSTS = [("x86_64-linux-gnu",    "linux64",      ""),
         ("x86_64-mingw32",      "windows64",    ".exe"),
         ("x86_64-apple-darwin", "macos-x86_64", ""),
         ("arm64-apple-darwin",  "macos-arm64",  "")]

new_files = []


def pack(name, version, entries):
    """Packs (source, path in archive) pairs and returns the details for the index."""
    path = OUT / name
    with tarfile.open(path, "w:bz2") as tar:
        for src, arcname in entries:
            tar.add(src, arcname=arcname)
    data = path.read_bytes()
    new_files.append(path)
    return {"url": f"{REPO_URL}/releases/download/V{version}/{name}", "archiveFileName": name,
            "checksum": "SHA-256:" + hashlib.sha256(data).hexdigest(), "size": str(len(data))}


def find_deps(obj):
    """Finds the tool dependencies of the original core in installed.json."""
    if isinstance(obj, dict):
        if "toolsDependencies" in obj:
            return obj
        obj = list(obj.values())
    if isinstance(obj, list):
        for item in obj:
            found = find_deps(item)
            if found:
                return found
    return None


def board_names(src=SRC):
    """Reads all board names (<id>.name=...) from boards.txt."""
    names = []
    for line in (src / "boards.txt").read_text().splitlines():
        key, _, value = line.partition("=")
        parts = key.strip().split(".")
        if len(parts) == 2 and parts[1] == "name":
            names.append({"name": value.strip()})
    return names


def build_core():
    """Core archive: copy without tools/ and installed.json. platform.txt already
    points to the installed tools ({runtime.tools.ardudebug-bridge.path} etc.)."""
    stage = OUT / "stage" / f"ardudebug-avr-{VERSION}"
    shutil.rmtree(OUT / "stage", ignore_errors=True)
    shutil.copytree(SRC, stage, ignore=shutil.ignore_patterns("tools", "installed.json"))
    core = pack(f"ardudebug-avr-{VERSION}.tar.bz2", VERSION, [(stage, stage.name)])
    shutil.rmtree(OUT / "stage", ignore_errors=True)

    # Check: does the core archive contain the debug changes?
    with tarfile.open(OUT / f"ardudebug-avr-{VERSION}.tar.bz2") as t:
        hs0 = t.extractfile(f"ardudebug-avr-{VERSION}/cores/arduino/HardwareSerial0.cpp").read()
    print("Check HardwareSerial0.cpp:", "OK" if b"!defined(ARDUDEBUG)" in hs0 else "MISSING!")
    return core


def build_esp32():
    """ESP32 core archive: only boards.txt, platform.txt and the stub; the core
    itself comes from the esp32 package (build.core=esp32:esp32). Test files
    (platform.local.txt, test-bridge/) stay out. version= in platform.txt is
    set to the release."""
    stage = OUT / "stage" / f"ardudebug-esp32-{VERSION}"
    shutil.rmtree(OUT / "stage", ignore_errors=True)
    shutil.copytree(SRC_ESP32, stage,
                    ignore=shutil.ignore_patterns("platform.local.txt", "test-bridge", "*.o", "*.d"))
    txt = stage / "platform.txt"
    txt.write_text("\n".join(f"version={VERSION}" if line.startswith("version=") else line
                             for line in txt.read_text().splitlines()) + "\n")
    core = pack(f"ardudebug-esp32-{VERSION}.tar.bz2", VERSION, [(stage, stage.name)])
    shutil.rmtree(OUT / "stage", ignore_errors=True)
    return core


def build_tools():
    """Archives of bridge, monitor and avr-gdb for all systems."""
    bridge, monitor, gdb = [], [], []
    for host, tag, ext in HOSTS:
        b = pack(f"ardudebug-bridge-{VERSION}-{tag}.tar.bz2", VERSION, [
            (TOOLS / tag / f"ardudebug-bridge{ext}", f"ardudebug-bridge/ardudebug-bridge{ext}"),
            (DUMMY, "ardudebug-bridge/dummy.cfg")])
        m = pack(f"ardudebug-monitor-{VERSION}-{tag}.tar.bz2", VERSION, [
            (TOOLS / tag / f"ardudebug-monitor{ext}", f"ardudebug-monitor/ardudebug-monitor{ext}")])
        g = pack(f"ardudebug-gdb-{VERSION}-{tag}.tar.bz2", VERSION, [
            (TOOLS / tag / f"avr-gdb{ext}", f"ardudebug-gdb/bin/avr-gdb{ext}")])
        bridge.append(dict(host=host, **b))
        monitor.append(dict(host=host, **m))
        gdb.append(dict(host=host, **g))
    return [{"name": "ardudebug-bridge", "version": VERSION, "systems": bridge},
            {"name": "ardudebug-monitor", "version": VERSION, "systems": monitor},
            {"name": "ardudebug-gdb", "version": VERSION, "systems": gdb}]


def main():
    OUT.mkdir(exist_ok=True)
    index = json.loads(INDEX.read_text())
    package = index["packages"][0]

    print(f"Building bridge, monitor and avr-gdb {VERSION}")
    package["tools"] = [t for t in package["tools"] if t["version"] != VERSION] + build_tools()

    print(f"Building core {VERSION}")
    deps = find_deps(json.loads((SRC / "installed.json").read_text()))["toolsDependencies"]
    own_tools = [{"packager": "ardudebug", "name": n, "version": VERSION}
                 for n in ("ardudebug-bridge", "ardudebug-gdb")]
    # the monitor only as monitorDependencies, like Arduino's serial-monitor;
    # also in toolsDependencies the IDE listed it twice when installing
    platform = {"name": NAME, "architecture": "avr", "version": VERSION,
                "category": "Arduino", "boards": board_names(),
                "toolsDependencies": deps + own_tools,
                "monitorDependencies": [{"packager": "ardudebug", "name": "ardudebug-monitor"}],
                **build_core()}

    # ESP32: needs the esp32 package by Espressif (3.x) for core, compiler,
    # xtensa-esp32-elf-gdb and esptool. The index format can't express a
    # dependency on another platform; the build fails with "missing platform
    # esp32:esp32" without it (see README).
    print(f"Building ESP32 core {VERSION}")
    esp32 = {"name": NAME_ESP32, "architecture": "esp32", "version": VERSION,
             "category": "ESP32", "boards": board_names(SRC_ESP32),
             "help": {"online": f"{REPO_URL}#esp32"},
             "toolsDependencies": [{"packager": "ardudebug", "name": "ardudebug-bridge", "version": VERSION}],
             "monitorDependencies": [{"packager": "ardudebug", "name": "ardudebug-monitor"}],
             **build_esp32()}

    # Replace an existing entry of the same version and architecture (rebuild),
    # keep all others
    package["platforms"] = [p for p in package["platforms"]
                            if (p["architecture"], p["version"]) not in (("avr", VERSION), ("esp32", VERSION))]
    package["platforms"] += [platform, esp32]

    INDEX.write_text(json.dumps(index, indent=2) + "\n")
    print("\nVersions in the index:", ", ".join(f'{p["architecture"]} {p["version"]}' for p in package["platforms"]))
    print("Dependencies:", ", ".join(f"{d['name']} {d['version']}" for d in deps + own_tools))
    print(f"\nAttach to the GitHub release V{VERSION}:")
    for f in new_files:
        print("  ", f)
    print(f"Then commit and push {INDEX.name}.")


if __name__ == "__main__":
    main()

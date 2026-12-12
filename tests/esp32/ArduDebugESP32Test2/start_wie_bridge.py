#!/usr/bin/env python3
# ArduDebug ESP32 - Start wie die Bridge: ESP32 zuruecksetzen, Kennbyte 0x02
# schicken, auf die Quittung 0x02 warten. Danach steht der Stub vor setup()
# und GDB kann sich verbinden. Braucht pyserial (python3-serial).
import sys, time
import serial

port = sys.argv[1] if len(sys.argv) > 1 else "/dev/ttyUSB0"
s = serial.Serial()
s.port, s.baudrate, s.timeout = port, 115200, 0.01
s.dtr = False   # IO0 bleibt oben: normaler Start, kein Bootloader
s.rts = False
s.open()
s.rts = True    # EN unten: Reset
time.sleep(0.1)
s.rts = False   # EN oben: ESP32 startet
t0 = time.time()
ok = False
while time.time() - t0 < 3:
    s.write(b"\x02")
    if b"\x02" in s.read(64):
        ok = True
        break
print("Quittung nach %.2f s: Stub steht vor setup()" % (time.time() - t0) if ok
      else "Keine Quittung - Debug-Build hochgeladen (Fuer Debugging optimieren)?")
s.close()

// ArduDebug ESP32 - DebugSerial: Serial ueber den Debugger, wie beim AVR-Paket
// Mit Debugger gehen Ausgaben als GDB-Ausgabepakete ($O<hex>#xx) ueber den
// Stub; die Bridge zeigt sie im Terminal "gdb-server" und im Seriellen
// Monitor. Eingaben schickt die Bridge als 0x01 + Zeichen, solange der Sketch
// laeuft. Ohne Debugger gestartet (Debug-Build, aber nur hochgeladen) reicht
// DebugSerial alles an den normalen Serial0 durch.
//
// platform.txt bindet die Datei in Debug-Builds per -include in jede Datei
// ein. Wirksam nur in C++ (Sketch und Bibliotheken), nicht im Core: Den
// uebersetzt das esp32-Paket mit -DARDUINO_CORE_BUILD.

#pragma once
#if defined(__cplusplus) && defined(ARDUDEBUG) && !defined(ARDUINO_CORE_BUILD)

#include <Arduino.h>  // zuerst, damit HardwareSerial.h sein Serial schon definiert hat

extern "C" {
size_t ardudebug_write(const uint8_t *buf, size_t len);
int ardudebug_rx_available(void);
int ardudebug_rx_peek(void);
int ardudebug_rx_read(void);
int ardudebug_plain(void);
}

class DebugSerial : public Stream {
 public:
  template <typename... A> void begin(A... a) {  // mit Debugger: Baudrate egal
    if (ardudebug_plain()) Serial0.begin(a...);
  }
  void end() { if (ardudebug_plain()) Serial0.end(); }
  void setDebugOutput(bool on) { if (ardudebug_plain()) Serial0.setDebugOutput(on); }
  int available() override { return ardudebug_plain() ? Serial0.available() : ardudebug_rx_available(); }
  int peek() override { return ardudebug_plain() ? Serial0.peek() : ardudebug_rx_peek(); }
  int read() override { return ardudebug_plain() ? Serial0.read() : ardudebug_rx_read(); }
  int availableForWrite() { return ardudebug_plain() ? Serial0.availableForWrite() : 128; }
  void flush() { if (ardudebug_plain()) Serial0.flush(); }
  size_t write(uint8_t c) override { return write(&c, 1); }
  size_t write(const uint8_t *b, size_t n) override {
    return ardudebug_plain() ? Serial0.write(b, n) : ardudebug_write(b, n);
  }
  using Print::write;
  operator bool() const { return ardudebug_plain() ? (bool)Serial0 : true; }
};

inline DebugSerial DebugSerial0;

#undef Serial
#define Serial DebugSerial0

#endif

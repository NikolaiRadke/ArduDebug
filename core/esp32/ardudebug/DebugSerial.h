// ArduDebug ESP32 - DebugSerial: Serial ueber den Debugger, wie beim AVR-Paket
// Ausgaben gehen als GDB-Ausgabepakete ($O<hex>#xx) ueber den Stub; die
// Bridge zeigt sie im Terminal "gdb-server", GDB allein in seiner Konsole.
// Eingaben schickt die Bridge als 0x01 + Zeichen, solange der Sketch laeuft.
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
}

class DebugSerial : public Stream {
 public:
  template <typename... A> void begin(A...) {}  // Baudrate, Pins usw. egal
  void end() {}
  void setDebugOutput(bool) {}
  int available() override { return ardudebug_rx_available(); }
  int peek() override { return ardudebug_rx_peek(); }
  int read() override { return ardudebug_rx_read(); }
  int availableForWrite() { return 128; }
  void flush() {}
  size_t write(uint8_t c) override { return ardudebug_write(&c, 1); }
  size_t write(const uint8_t *b, size_t n) override { return ardudebug_write(b, n); }
  using Print::write;
  operator bool() const { return true; }
};

inline DebugSerial DebugSerial0;

#undef Serial
#define Serial DebugSerial0

#endif

# Newsblog

## 2026

* **12.12.2026** Release **V1.8.8-8**: AI agents can debug the ESP32 too (`ardudebug-bridge run`). Reading the ESP32's Serial output no longer slows the board down.  
* **12.12.2026** Release **V1.8.8-7**: ESP32 support: the classic ESP32 (ESP32 Dev Module) can be debugged with the debug button over the normal USB cable, see [ESP32](https://github.com/NikolaiRadke/ArduDebug#esp32). Needs *esp32 by Espressif* 3.x or 4.x.  
* **02.12.2026** Release **V1.8.8-6**: AI agents like Claude Code can debug on the board: `ardudebug-bridge run` stops the sketch at a line and reads variables, `ardudebug-bridge serial` reads the Serial output, a skill tells the agent how. The bridge checks that the program on the board is the sketch you debug and stops with a clear message otherwise.  
* **14.11.2026** Release **V1.8.8-5**: Leonardo on Windows works again, uploads work while the program is stopped.  
* **14.11.2026** Release **V1.8.8-4**: own Serial Monitor: Serial Monitor and Serial Plotter keep working while you debug. Debug builds are readable in the Serial Monitor without a debug session. Steps no longer stop in helper functions of the compiler.  
* **07.11.2026** Release **V1.8.8-3**: Pause stops at the sketch line the program is working on.  
* **07.11.2026** Release **V1.8.8-2**: Pause stops at the start of loop() instead of main()
* **07.11.2026** Release **V1.8.8-1**: Debugger stays in sketch and skips main.cpp.
* **13.10.2026** Release **V1.8.8-0**: the first stable release.  
* **12.10.2026** Release **V0.7.0** with Leonardo and all ATmega32U4 boards, the complete board list of Arduino AVR Boards.  
* **11.10.2026** Release **V0.6.0** with all interrupts keep running while breakpoints are set: millis(), tone(), Servo, Wire, etc.
* **11.10.2026** Release **V0.5.0** with Peripherals view (ports, timers, ADC, etc.).  
* **11.10.2026** Release **V0.4.0** with much improved performance again und less flash usage (1.4 KB).  
* **11.10.2026** Release **V0.3.1** with much improved performance.  
* **11.10.2026** Release **V0.3.0** with Serial.read() support.  
* **11.10.2026** Release **V0.2.0** with debugging from the very start, variables view, attachInterrupt(), tested on Windows.  
* **11.10.2026** Release **V0.1.9** with optimized Windows Bridge and attachInterrupt() support.  
* **11.10.2026** Release **V0.1.8** with LTO menu.  
* **10.10.2026** Release **V0.1.6** with own init() support.  
* **10.10.2026** Release **V0.1.5** with serial output support.  
* **09.10.2026** Release **V0.1.2** with Linux, Windows and macOS support.  
* **09.10.2026** Release **V0.1.1** with Linux und Windows support.  
* **09.10.2026** First release **V0.1.0** for Linux  


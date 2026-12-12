// ArduDebug ESP32: Einstieg in Assembler (ohne entry) und Ereignis-Log
// Die Entscheidung und das GDB-Protokoll stehen in gdb_stub.c.
// Uebersetzt von platform.txt (recipe.hooks.linking.prelink.91), immer gelinkt.
//
// Ablauf: break/IBREAK/ICOUNT -> _xt_debugexception -> _xt_panic
//         -> call4 __wrap_panicHandler (hier).
// _xt_panic laeuft im Register-Fenster des unterbrochenen Codes und hat dort
// a1 auf den Exception-Frame gesetzt. Ein normaler C-Wrapper (entry) kann
// schon beim Eintritt aeltere Fenster auslagern - mit diesem falschen a1 an
// die falsche Stelle im Stack. Deshalb hier ohne entry, im selben Fenster:
//   1. a1 = alter Stackpointer, alle aelteren Fenster sauber auslagern
//   2. C-Funktion ardudebug_break() (gdb_stub.c): Ist das unser Halt? Dann
//      mit GDB reden, bis "weiter" oder "Schritt" kommt.
//   3. ja:   Register aus dem Frame, rfi 6 (PC/PS aus ad_resume_pc/_ps)
//      nein: weiter an den echten panicHandler (kehrt nicht zurueck)

#include <stdint.h>
#include "esp_attr.h"

// Log fuer den naechsten Start (ueberlebt Panic- und Watchdog-Resets)
#define AD_LOGN 8
RTC_NOINIT_ATTR volatile uint32_t ad_magic;    // 0xAD = Log gueltig
RTC_NOINIT_ATTR volatile uint32_t ad_n;        // Anzahl Eintraege
RTC_NOINIT_ATTR volatile uint32_t ad_log[AD_LOGN][4];  // Typ|PRID<<16, a, b, c
RTC_NOINIT_ATTR volatile uint32_t ad_resumed;  // wie oft der Rueckweg startete
RTC_NOINIT_ATTR volatile uint32_t ad_lastpc;   // PC beim letzten panicHandler-Aufruf
RTC_NOINIT_ATTR volatile uint32_t ad_lastcause;  // Grund (1 = Debug-Exception)
RTC_NOINIT_ATTR volatile uint32_t ad_stage;    // wie weit der Stub beim letzten Halt kam

volatile uint32_t ad_resume_pc;
volatile uint32_t ad_resume_ps;

void __real_panicHandler(void *frame);
void __real_xt_unhandled_exception(void *frame);
uint32_t ardudebug_break(uint32_t *f);

// XtExcFrame: 12 = A0, 16 = A1
asm(
  "    .section .iram1.ardudebug_wrap,\"ax\"\n"
  "    .align   4\n"
  ".Lad_spill:   .word xthal_window_spill_nw\n"
  ".Lad_break:   .word ardudebug_break\n"
  ".Lad_real:    .word __real_panicHandler\n"
  ".Lad_restore: .word _xt_context_restore\n"
  ".Lad_ps:      .word ad_resume_ps\n"
  ".Lad_pc:      .word ad_resume_pc\n"
  ".Lad_lastpc:  .word ad_lastpc\n"
  ".Lad_lastcs:  .word ad_lastcause\n"
  "    .global  __wrap_panicHandler\n"
  "    .type    __wrap_panicHandler,@function\n"
  "    .align   4\n"
  "__wrap_panicHandler:\n"         // per call4, kein entry: a6 = Frame
  "    l32r   a9, .Lad_lastpc\n"    // Spur fuer jeden Panic: PC und Grund
  "    l32i   a8, a6, 4\n"
  "    s32i   a8, a9, 0\n"
  "    l32r   a9, .Lad_lastcs\n"
  "    l32i   a8, a6, 80\n"
  "    s32i   a8, a9, 0\n"
  "    memw\n"
  "    beqi   a8, 1, 2f\n"          // 1 = Debug-Exception: ansehen
  "    l32r   a8, .Lad_real\n"      // alles andere unveraendert an den
  "    jx     a8\n"                 // echten Handler (wie direkt per call4)
  "2:\n"
  "    mov    a5, a6\n"             // a5 = Frame (bleibt ueberall erhalten)
  "    l32i   a1, a5, 16\n"         // a1 = alter Stackpointer
  "    rsr    a8, ps\n"
  "    movi   a9, 0x10\n"
  "    or     a9, a8, a9\n"
  "    wsr    a9, ps\n"             // EXCM = 1 waehrend des Auslagerns
  "    rsync\n"
  "    l32r   a2, .Lad_spill\n"
  "    callx0 a2\n"                 // aeltere Fenster auf den Stack
  "    wsr    a8, ps\n"             // PS zurueck (a8 bleibt erhalten)
  "    rsync\n"
  "    mov    a1, a5\n"             // Stack fuer C: unterhalb des Frames
  "    mov    a10, a5\n"
  "    l32r   a2, .Lad_break\n"
  "    callx8 a2\n"                 // a10 = 1: unser Halt
  "    bnez   a10, 1f\n"
  "    mov    a6, a5\n"             // nicht unser: echter Handler
  "    l32r   a2, .Lad_real\n"
  "    callx4 a2\n"                 // kehrt nicht zurueck
  "1:\n"
  "    mov    a1, a5\n"
  "    l32r   a2, .Lad_restore\n"
  "    callx0 a2\n"                 // a2..a15, SAR, Loop-Register
  "    l32r   a0, .Lad_ps\n"
  "    l32i   a0, a0, 0\n"
  "    wsr    a0, eps6\n"           // PS des unterbrochenen Codes
  "    l32r   a0, .Lad_pc\n"
  "    l32i   a0, a0, 0\n"
  "    wsr    a0, epc6\n"           // hier geht es weiter
  "    l32i   a0, a1, 12\n"         // A0
  "    l32i   a1, a1, 16\n"         // A1
  "    rsync\n"
  "    rfi    6\n"                  // PS <- EPS6, PC <- EPC6
  "    .size    __wrap_panicHandler, . - __wrap_panicHandler\n"
  "    .previous\n"
);

void IRAM_ATTR adlog(uint32_t type, uint32_t a, uint32_t b, uint32_t c) {
  uint32_t prid, i = ad_n;
  asm volatile("rsr %0, 235" : "=a"(prid));  // 235 = PRID (CPU-Kennung)
  if (i < AD_LOGN) {
    ad_log[i][0] = type | (prid << 16);
    ad_log[i][1] = a;
    ad_log[i][2] = b;
    ad_log[i][3] = c;
    ad_n = i + 1;
  }
}

void IRAM_ATTR __wrap_xt_unhandled_exception(void *frame) {
  uint32_t *f = (uint32_t *)frame;
  adlog(7, f[1], f[20], f[21]);  // Exception: PC, EXCCAUSE, EXCVADDR
  __real_xt_unhandled_exception(frame);
}

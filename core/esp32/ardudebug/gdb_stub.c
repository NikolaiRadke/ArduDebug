// ArduDebug ESP32: GDB-Stub (Remote Serial Protocol) im Debug-Handler
// Laeuft auf dem angehaltenen Kern mit gesperrten Interrupts (INTLEVEL 4) und
// spricht ueber UART0 direkt mit GDB (Register abfragen, ohne Treiber).
// Registerformat wie esp_gdbstub von ESP-IDF fuer den ESP32: 105 Register,
// a0..a15 als ar0..ar15 mit windowbase 0 und windowstart 1.
//
// Unterstuetzt: ? g G p P m M c s Z0/Z1 z0/z1 (2 Hardware-Breakpoints) D k
//               qSupported qAttached qC qfThreadInfo qsThreadInfo H T
//               Pause (Ctrl-C) und Neu-Verbinden, waehrend der Sketch laeuft
//               Serial ueber den Debugger wie beim AVR (DebugSerial.h):
//               Ausgabe als $O<hex>#xx, Eingabe von der Bridge als 0x01 + Zeichen
//               Start wie beim AVR: Kennbyte 0x02 -> quittieren, vor setup() halten
//               Pause haelt im Sketch-Code (Tabelle ad_sketch_ranges), delay() bricht ab;
//               zweites Ctrl-C waehrend der Suche haelt sofort
// Noch nicht:   Watchpoints, FPU, ESP-IDF-Logausgaben (gehen noch roh raus)
//
// Uebersetzt und gelinkt von platform.txt (recipe.hooks.linking.prelink.90),
// Linker-Schalter: --wrap=panicHandler --wrap=xt_unhandled_exception
//                  --wrap=_Z5setupv (setup) --wrap=delay
// Nur im Debug-Build (ARDUDEBUG) aktiv, sonst reichen die Wrapper durch
// (Ende der Datei).
//
// Pause: ardudebug_init() haengt einen eigenen UART0-Interrupt an Kern 1.
// Kommt waehrend des Laufens 0x03 (Ctrl-C) oder '$' (GDB verbindet neu),
// schaltet der Interrupt einen Einzelschritt scharf (ICOUNTLEVEL 1): Nach
// der Rueckkehr aus dem Interrupt haelt der unterbrochene Code nach einem
// Befehl an. Waehrend des Haltens sind die Interrupts auf Kern 1 gesperrt,
// der Stub liest die UART dann wie bisher direkt.

#include <stdint.h>
#include <stddef.h>
#include "esp_attr.h"
#include "hal/uart_ll.h"
#include "soc/timer_group_reg.h"
#include "soc/soc.h"
#include "esp_intr_alloc.h"
#include "soc/interrupts.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "esp_timer.h"
#include "esp_task_wdt.h"
#include "esp_private/esp_clk.h"
#include <stdbool.h>

#ifdef ARDUDEBUG

// Baudrate nach dem Kennbyte (vorher 115200 wie Bootloader und Bridge)
#define AD_FAST_BAUD 921600

#ifndef TIMG_WDT_WKEY_VALUE
#define TIMG_WDT_WKEY_VALUE 0x50D83AA1
#endif

extern volatile uint32_t ad_resume_pc, ad_resume_ps, ad_resumed, ad_stage;
void adlog(uint32_t type, uint32_t a, uint32_t b, uint32_t c);

#define RSR(sr, v) asm volatile("rsr %0, " #sr : "=a"(v))
#define WSR(sr, v) asm volatile("wsr %0, " #sr "\n isync" :: "a"(v))

// ---------------------------------------------------------------- Zustand

static uint32_t s_ps;              // PS des angehaltenen Codes (aus EPS6)
static uint32_t s_waiting;         // GDB wartet auf eine Stop-Meldung
static uint32_t s_int_pending;     // Ctrl-C kam, waehrend der Kern stand
static uint32_t s_plain = 1;       // ohne Debugger gestartet: Serial ganz normal
static uint32_t s_to_sketch;       // Schritt aus dem Sketch heraus: weiter bis Sketch
static uint32_t s_to_sketch_t0;    // CCOUNT beim Start dieses Schritts
static uint32_t s_cont_after_step; // nach dem Schritt ohne Halt weiter
static uint32_t s_bp_addr[2];      // Hardware-Breakpoints IBREAKA0/1
static uint32_t s_bp_used;         // Bit 0/1: Slot belegt
static uint32_t s_bp_masked;       // Bit 0/1: fuer einen Schritt abgeschaltet
static uint32_t s_sig = 5;         // letzter Halt-Grund: 5 SIGTRAP, 2 SIGINT
static volatile uint32_t s_pause_req;  // Pause vom UART-Interrupt angefordert
static volatile uint32_t s_pause_nak;  // Pause durch '$': Paket neu anfordern
static volatile uint32_t s_pause_force;  // zweites Ctrl-C oder '$': sofort halten
static volatile uint32_t s_pause_t0;     // CCOUNT bei der Pause-Anforderung

static volatile uint32_t s_halted;     // Kern 1 steht im Stub, UART gehoert GDB
static uint32_t s_debug_core = 1;      // Kern, der debuggt wird (aus ardudebug_init)
static volatile uint32_t s_uart_lock;  // 1 = ein Ausgabepaket wird gerade gesendet

// Eingaben fuer den Sketch (von der Bridge als 0x01 + Zeichen)
static volatile uint8_t s_rx[256];
static volatile uint8_t s_rx_head, s_rx_tail;
static uint32_t s_rx_mark;             // vorheriges Byte war 0x01

// Live-Spur der Pause-Suche (liest Kern 0 im Test-Sketch)
volatile uint32_t ad_search_steps;       // Schritte der laufenden Suche
volatile uint32_t ad_search_pc;          // PC beim letzten Schritt
volatile uint32_t ad_search_ps;          // PS beim letzten Schritt
uint32_t ardudebug_pause_flags(void) {   // Bit 0 req, 1 force, 2 halted
  return s_pause_req | (s_pause_force << 1) | (s_halted << 2);
}

static DRAM_ATTR char s_pkt[1100];
static DRAM_ATTR char s_out[1100];
static const DRAM_ATTR char hexd[] = "0123456789abcdef";

// ---------------------------------------------------------------- Hardware

// Interrupt-Watchdog (Timergruppe 1) fuettern, solange wir angehalten sind
static inline __attribute__((always_inline)) void wdt_feed(void) {
  REG_WRITE(TIMG_WDTWPROTECT_REG(1), TIMG_WDT_WKEY_VALUE);
  REG_WRITE(TIMG_WDTFEED_REG(1), 1);
  REG_WRITE(TIMG_WDTWPROTECT_REG(1), 0);
}

static uint8_t IRAM_ATTR uart_getc(void) {
  uint8_t c;
  while (uart_ll_get_rxfifo_len(&UART0) == 0) wdt_feed();
  uart_ll_read_rxfifo(&UART0, &c, 1);
  return c;
}

static void IRAM_ATTR uart_putc(char c) {
  while (uart_ll_get_txfifo_len(&UART0) == 0) wdt_feed();
  uart_ll_write_txfifo(&UART0, (const uint8_t *)&c, 1);
}

static void IRAM_ATTR ibreak_apply(void) {
  uint32_t en = s_bp_used & ~s_bp_masked;
  WSR(96, en);  // 96 = IBREAKENABLE
}

static void IRAM_ATTR ibreak_addr(int slot, uint32_t a) {
  if (slot == 0) WSR(128, a);  // 128 = IBREAKA0
  else           WSR(129, a);  // 129 = IBREAKA1
}

// Einzelschritt: nach rfi 6 laeuft genau ein Befehl des angehaltenen Codes
static void IRAM_ATTR step_arm(void) {
  uint32_t level = (s_ps & 0xF) + 1;
  uint32_t count = 0xFFFFFFFE;  // -2
  WSR(236, count);              // 236 = ICOUNT
  WSR(237, level);              // 237 = ICOUNTLEVEL
}

static void IRAM_ATTR step_disarm(void) {
  uint32_t zero = 0;
  WSR(237, zero);
}

// Schritt fuer die Pause-Suche: nur Code auf Ebene 0 zaehlen (keine Interrupts)
static void IRAM_ATTR step_arm_level0(void) {
  uint32_t level = 1, count = 0xFFFFFFFE;
  WSR(236, count);
  WSR(237, level);
}

// Sketch-Code: Tabelle mit Adressbereichen [von, bis). Der Linker sortiert
// die Funktionen beim ESP32 nach eigenen Regeln, Marker um den Sketch
// funktionieren deshalb nicht. Spaeter fuellt die Bridge die Tabelle aus den
// Debug-Informationen der ELF-Datei (per M-Paket), im Test GDB mit set var.
// Ist sie leer, haelt die Pause sofort, wo sie gerade ist.
#define AD_RANGES 16
volatile uint32_t ad_sketch_count;
volatile uint32_t ad_sketch_ranges[AD_RANGES][2];

static int IRAM_ATTR pc_in_sketch(uint32_t pc) {
  uint32_t n = ad_sketch_count;
  if (n == 0) return 1;
  if (n > AD_RANGES) n = AD_RANGES;
  pc = (pc & 0x3FFFFFFF) | 0x40000000;
  for (uint32_t i = 0; i < n; i++)
    if (pc >= ad_sketch_ranges[i][0] && pc < ad_sketch_ranges[i][1]) return 1;
  return 0;
}

// FreeRTOS-Tick dieses Kerns (CCOMPARE0) vor dem Weiterlaufen neu stellen.
// CCOUNT laeuft waehrend des Haltens weiter und ueberlaeuft alle ~18 s. Nach
// langem Halt laege CCOMPARE0 sonst in der Vergangenheit, der naechste Tick
// kaeme erst nach einem CCOUNT-Ueberlauf, und der Interrupt-Watchdog schlaegt zu.
static void IRAM_ATTR tick_kick(void) {
  uint32_t cc;
  RSR(234, cc);    // 234 = CCOUNT
  cc += 2400;      // in 10 us
  WSR(240, cc);    // 240 = CCOMPARE0
}

// 24-Bit-Befehl an pc lesen, nur mit ausgerichteten 32-Bit-Zugriffen
static uint32_t IRAM_ATTR insn24(uint32_t pc) {
  volatile uint32_t *p = (volatile uint32_t *)(pc & ~3u);
  uint32_t sh = (pc & 3) * 8;
  uint32_t v = p[0] >> sh;
  if (sh > 8) v |= p[1] << (32 - sh);
  return v & 0xFFFFFF;
}

// ---------------------------------------------------------------- Speicher

extern char _text_start[] __attribute__((weak));
extern char _text_end[] __attribute__((weak));
extern char _rodata_start[] __attribute__((weak));
extern char _rodata_end[] __attribute__((weak));

static int IRAM_ATTR in(uint32_t a, uint32_t n, uint32_t lo, uint32_t hi) {
  return a >= lo && a + n <= hi && a + n >= a;
}

static int IRAM_ATTR mem_ok(uint32_t a, uint32_t n, int write) {
  if (in(a, n, 0x3FFAE000, 0x40000000)) return 1;  // internes DRAM
  if (in(a, n, 0x3FF80000, 0x3FF82000)) return 1;  // RTC FAST
  if (in(a, n, 0x50000000, 0x50002000)) return 1;  // RTC SLOW
  if (write) return 0;
  if (in(a, n, 0x3FF00000, 0x3FF80000)) return 1;  // Peripherie
  if (in(a, n, 0x40000000, 0x40060000)) return 1;  // ROM
  if (in(a, n, 0x40080000, 0x400A0000)) return 1;  // IRAM
  if (_text_start && in(a, n, (uint32_t)_text_start, (uint32_t)_text_end)) return 1;
  if (_rodata_start && in(a, n, (uint32_t)_rodata_start, (uint32_t)_rodata_end)) return 1;
  return 0;
}

static uint8_t IRAM_ATTR mem_rd(uint32_t a) {
  // Befehlsbus und Peripherie nur mit ausgerichteten 32-Bit-Zugriffen
  if (a >= 0x40000000 || (a >= 0x3FF00000 && a < 0x3FF80000)) {
    uint32_t w = *(volatile uint32_t *)(a & ~3u);
    return (uint8_t)(w >> ((a & 3) * 8));
  }
  return *(volatile uint8_t *)a;
}

// ---------------------------------------------------------------- Hex

static int IRAM_ATTR hexval(char c) {
  if (c >= '0' && c <= '9') return c - '0';
  if (c >= 'a' && c <= 'f') return c - 'a' + 10;
  if (c >= 'A' && c <= 'F') return c - 'A' + 10;
  return -1;
}

static uint32_t IRAM_ATTR get_hex(const char **p) {
  uint32_t v = 0;
  int d;
  while ((d = hexval(**p)) >= 0) { v = (v << 4) | d; (*p)++; }
  return v;
}

static IRAM_ATTR char *put_byte(char *o, uint8_t b) {
  *o++ = hexd[b >> 4];
  *o++ = hexd[b & 15];
  return o;
}

static IRAM_ATTR char *put_word(char *o, uint32_t v) {  // little endian
  for (int i = 0; i < 4; i++) o = put_byte(o, v >> (8 * i));
  return o;
}

static uint32_t IRAM_ATTR get_word(const char **p) {  // little endian
  uint32_t v = 0;
  for (int i = 0; i < 4; i++) {
    int h = hexval((*p)[0]), l = hexval((*p)[1]);
    if (h < 0 || l < 0) break;
    v |= (uint32_t)((h << 4) | l) << (8 * i);
    *p += 2;
  }
  return v;
}

// ---------------------------------------------------------------- Pakete

static void IRAM_ATTR get_packet(void) {
  for (;;) {
    char c;
    while ((c = uart_getc()) != '$')     // Acks und Muell ueberspringen,
      if (c == 0x03) s_int_pending = 1;  // Ctrl-C aber merken
    uint8_t sum = 0;
    int n = 0;
    while ((c = uart_getc()) != '#') {
      if (c == '$') { sum = 0; n = 0; continue; }
      if (n < (int)sizeof(s_pkt) - 1) s_pkt[n++] = c;
      sum += (uint8_t)c;
    }
    s_pkt[n] = 0;
    int h = hexval(uart_getc()), l = hexval(uart_getc());
    if (h >= 0 && l >= 0 && ((h << 4) | l) == sum) { uart_putc('+'); return; }
    uart_putc('-');
  }
}

// Sendet ein Paket mit Lauflaengenkodierung (GDB-Protokoll: "X*n" heisst
// X und n-29 Wiederholungen). Die Register sind zur Haelfte Nullen
// (ar16..ar63, FPU), so wird das g-Paket weniger als halb so lang.
// n darf nicht '#' oder '$' ergeben (6 oder 7 Wiederholungen).
static void IRAM_ATTR put_packet(const char *d) {
  for (;;) {
    uint8_t sum = 0;
    uart_putc('$');
    for (const char *p = d; *p;) {
      char c = *p;
      uint32_t run = 1;
      while (p[run] == c && run < 98) run++;
      p += run;
      while (run > 0) {
        if (run < 4) {
          uart_putc(c);
          sum += (uint8_t)c;
          run--;
          continue;
        }
        uint32_t n = run - 1;            // Wiederholungen nach dem ersten
        if (n == 6 || n == 7) n = 5;
        char k = (char)(n + 29);
        uart_putc(c);
        uart_putc('*');
        uart_putc(k);
        sum += (uint8_t)c + (uint8_t)'*' + (uint8_t)k;
        run -= n + 1;
      }
    }
    uart_putc('#');
    uart_putc(hexd[sum >> 4]);
    uart_putc(hexd[sum & 15]);
    char c;
    do {
      c = uart_getc();
      if (c == 0x03) s_int_pending = 1;
    } while (c != '+' && c != '-');
    if (c == '+') return;
  }
}

// ---------------------------------------------------------------- Register

#define NREGS 105  // pc, ar0..ar63, ..., f0..f15, fcr, fsr (wie esp_gdbstub)

static uint32_t IRAM_ATTR pc_addr(uint32_t pc) {
  return (pc & 0x3FFFFFFF) | 0x40000000;
}

// XtExcFrame: [1]=PC, [3..18]=A0..A15, [19]=SAR, [22]=LBEG, [23]=LEND, [24]=LCOUNT
static uint32_t IRAM_ATTR reg_get(uint32_t *f, int i) {
  uint32_t v = 0;
  if (i == 0) return pc_addr(f[1]);
  if (i <= 16) return f[3 + i - 1];  // a0..a15
  if (i <= 64) return 0;             // ar16..ar63: andere Fenster, liegen im Stack
  switch (i) {
    case 65: return f[22];           // lbeg
    case 66: return f[23];           // lend
    case 67: return f[24];           // lcount
    case 68: return f[19];           // sar
    case 69: return 0;               // windowbase
    case 70: return 1;               // windowstart
    case 71: RSR(176, v); return v;  // configid0
    case 72: RSR(208, v); return v;  // configid1
    case 73: return (s_ps & 0x20) ? (s_ps & ~0x10u) : s_ps;  // ps (ohne EXCM)
    case 74: asm volatile("rur.threadptr %0" : "=a"(v)); return v;
    case 75: RSR(4, v); return v;    // br
    case 76: RSR(12, v); return v;   // scompare1
    case 77: RSR(16, v); return v;   // acclo
    case 78: RSR(17, v); return v;   // acchi
    case 79: RSR(32, v); return v;   // m0
    case 80: RSR(33, v); return v;   // m1
    case 81: RSR(34, v); return v;   // m2
    case 82: RSR(35, v); return v;   // m3
  }
  return 0;                          // expstate, f64*, FPU: noch nicht
}

static void IRAM_ATTR reg_set(uint32_t *f, int i, uint32_t v) {
  if (i == 0) f[1] = v;
  else if (i <= 16) f[3 + i - 1] = v;
  else if (i == 68) f[19] = v;
  // andere Register: ignoriert
}

// ---------------------------------------------------------------- Befehle

static void IRAM_ATTR bp_insert(uint32_t a) {
  for (int s = 0; s < 2; s++)
    if ((s_bp_used & (1u << s)) && s_bp_addr[s] == a) { put_packet("OK"); return; }
  for (int s = 0; s < 2; s++) {
    if (!(s_bp_used & (1u << s))) {
      s_bp_addr[s] = a;
      s_bp_used |= 1u << s;
      ibreak_addr(s, a);
      ibreak_apply();
      put_packet("OK");
      return;
    }
  }
  put_packet("E01");  // nur 2 Hardware-Breakpoints
}

static void IRAM_ATTR bp_remove(uint32_t a) {
  for (int s = 0; s < 2; s++)
    if ((s_bp_used & (1u << s)) && s_bp_addr[s] == a) s_bp_used &= ~(1u << s);
  ibreak_apply();
  put_packet("OK");
}

static void IRAM_ATTR bp_clear_all(void) {
  s_bp_used = 0;
  s_bp_masked = 0;
  ibreak_apply();
}

// Breakpoints genau am aktuellen PC fuer einen Schritt abschalten,
// sonst loest der Breakpoint sofort wieder aus, statt den Befehl auszufuehren
static uint32_t IRAM_ATTR mask_at_pc(uint32_t *f) {
  uint32_t pc = pc_addr(f[1]);
  s_bp_masked = 0;
  for (int s = 0; s < 2; s++)
    if ((s_bp_used & (1u << s)) && s_bp_addr[s] == pc) s_bp_masked |= 1u << s;
  ibreak_apply();
  return s_bp_masked;
}

// Ist der Befehl am PC ein Ruecksprung aus dem Sketch in fremden Code?
// Das betrifft vor allem das Ende von setup() und loop(): Sie kehren in
// __wrap__Z5setupv zurueck. GDB wuerde dort anhalten (und gdb_stub.c zeigen)
// oder loop() als Unterprogramm ueberspringen und nie wieder halten. Der Stub
// schreitet deshalb selbst weiter, bis der PC wieder im Sketch liegt, also
// am Anfang von loop().
static uint32_t IRAM_ATTR returns_out_of_sketch(uint32_t *f) {
  uint32_t pc = pc_addr(f[1]);
  if (!pc_in_sketch(pc)) return 0;
  uint32_t i = insn24(pc);
  int ret = (i & 0xFFFF) == 0xF01D || (i & 0xFFFF) == 0xF00D  // RETW.N, RET.N
            || i == 0x000090 || i == 0x000080;                   // RETW, RET
  if (!ret) return 0;
  uint32_t to = (f[3] & 0x3FFFFFFF) | (pc & 0xC0000000);       // a0 (Fenster-Bits weg)
  return !pc_in_sketch(to);
}

static void IRAM_ATTR cmd_g(uint32_t *f) {
  char *o = s_out;
  for (int i = 0; i < NREGS; i++) o = put_word(o, reg_get(f, i));
  *o = 0;
  put_packet(s_out);
}

static void IRAM_ATTR cmd_G(uint32_t *f, const char *p) {
  for (int i = 0; i < NREGS && hexval(p[0]) >= 0; i++) reg_set(f, i, get_word(&p));
  put_packet("OK");
}

static void IRAM_ATTR cmd_m(const char *p) {
  uint32_t a = get_hex(&p);
  if (*p++ != ',') { put_packet("E01"); return; }
  uint32_t n = get_hex(&p);
  if (n > (sizeof(s_out) - 1) / 2) n = (sizeof(s_out) - 1) / 2;
  if (!mem_ok(a, n, 0)) { put_packet("E03"); return; }
  char *o = s_out;
  for (uint32_t i = 0; i < n; i++) o = put_byte(o, mem_rd(a + i));
  *o = 0;
  put_packet(s_out);
}

static void IRAM_ATTR cmd_M(const char *p) {
  uint32_t a = get_hex(&p);
  if (*p++ != ',') { put_packet("E01"); return; }
  uint32_t n = get_hex(&p);
  if (*p++ != ':') { put_packet("E01"); return; }
  if (!mem_ok(a, n, 1)) { put_packet("E03"); return; }
  for (uint32_t i = 0; i < n; i++) {
    int h = hexval(p[0]), l = hexval(p[1]);
    if (h < 0 || l < 0) break;
    *(volatile uint8_t *)(a + i) = (uint8_t)((h << 4) | l);
    p += 2;
  }
  put_packet("OK");
}

static int IRAM_ATTR starts(const char *s, const char *pre) {
  while (*pre) if (*s++ != *pre++) return 0;
  return 1;
}

static void IRAM_ATTR cmd_q(const char *p) {
  if (starts(p, "qSupported"))        put_packet("PacketSize=400");
  else if (starts(p, "qAttached"))    put_packet("1");
  else if (starts(p, "qC"))           put_packet("QC1");
  else if (starts(p, "qfThreadInfo")) put_packet("m1");
  else if (starts(p, "qsThreadInfo")) put_packet("l");
  else                                put_packet("");
}

// Vor dem Gespraech mit GDB: laufende Ausgabe von Kern 0 zu Ende senden lassen
static void IRAM_ATTR halt_enter(void) {
  uint32_t t0, t;
  s_halted = 1;
  asm volatile("memw");
  RSR(234, t0);
  while (s_uart_lock) {                          // hoechstens etwa 50 ms
    RSR(234, t);
    if (t - t0 > 12000000) break;
    wdt_feed();
  }
}

static void IRAM_ATTR put_sig(void) {
  char m[4] = { 'S', hexd[(s_sig >> 4) & 15], hexd[s_sig & 15], 0 };
  put_packet(m);
}

// Mit GDB reden, bis "weiter" oder "Schritt" kommt
static void IRAM_ATTR gdb_session(uint32_t *f) {
  if (s_pause_nak) { uart_putc('-'); s_pause_nak = 0; }  // GDB soll wiederholen
  if (s_waiting) { put_sig(); s_waiting = 0; }
  for (;;) {
    get_packet();
    const char *p = s_pkt;
    switch (p[0]) {
      case '?': s_int_pending = 0; put_sig(); break;  // neue Verbindung
      case 'g': cmd_g(f); break;
      case 'G': cmd_G(f, p + 1); break;
      case 'p': {
        p++;
        uint32_t i = get_hex(&p);
        char *o = put_word(s_out, i < NREGS ? reg_get(f, i) : 0);
        *o = 0;
        put_packet(s_out);
        break;
      }
      case 'P': {
        p++;
        uint32_t i = get_hex(&p);
        if (*p++ == '=') reg_set(f, i, get_word(&p));
        put_packet("OK");
        break;
      }
      case 'm': cmd_m(p + 1); break;
      case 'M': cmd_M(p + 1); break;
      case 'c':
      case 's':
        // Ctrl-C waehrend "next": GDB schickt 0x03, waehrend es zwischen zwei
        // Einzelschritten wartet. Dann nicht weiterlaufen, sondern als Pause
        // melden (SIGINT), sonst schreitet GDB ewig weiter.
        if (s_int_pending) {
          s_int_pending = 0;
          s_sig = 2;
          put_sig();
          break;
        }
        s_to_sketch = 0;
        if (p[0] == 's') {
          if (returns_out_of_sketch(f)) {
            s_to_sketch = 1;
            RSR(234, s_to_sketch_t0);
          }
          mask_at_pc(f);
          s_cont_after_step = 0;
          step_arm();
          s_waiting = 1;
          return;
        }
        if (mask_at_pc(f)) { s_cont_after_step = 1; step_arm(); }
        s_waiting = 1;
        return;
      case 'Z':
      case 'z': {
        char type = p[1];
        p += 2;
        if ((type != '0' && type != '1') || *p++ != ',') { put_packet(""); break; }
        uint32_t a = get_hex(&p);
        if (s_pkt[0] == 'Z') bp_insert(a); else bp_remove(a);
        break;
      }
      case 'D':
        bp_clear_all();
        put_packet("OK");
        s_waiting = 0;
        return;
      case 'k':
        bp_clear_all();
        s_waiting = 0;
        return;
      case 'H':
      case 'T': put_packet("OK"); break;
      case 'q': cmd_q(p); break;
      default: put_packet(""); break;  // nicht unterstuetzt
    }
  }
}

// ---------------------------------------------------------------- Einstieg

// Aufgerufen vom Assembler-Wrapper (panic_wrap.c) fuer jeden panicHandler-Aufruf.
// XtExcFrame: [1]=PC, [20]=EXCCAUSE. Rueckgabe 1 = unser Halt, Rueckweg gesetzt.
uint32_t IRAM_ATTR ardudebug_break(uint32_t *f) {
  uint32_t dc, eps6;
  RSR(233, dc);    // 233 = DEBUGCAUSE: Bit 0 ICOUNT, 1 IBREAK, 3 BREAK
  RSR(198, eps6);  // 198 = EPS6: PS des unterbrochenen Codes
  ad_stage = 1;                        // Spur: C-Teil erreicht
  adlog(9, f[1], dc, f[4]);            // Spur: PC, DEBUGCAUSE, Stackpointer
  if (f[20] != 1) {                    // kein Debug-Exception-Panic
    adlog(8, f[1], f[20], f[2]);
    return 0;
  }
  s_sig = 5;
  if (dc & 0x01) {                     // Einzelschritt fertig oder Pause
    step_disarm();
    if (s_pause_req) {
      // Pause: weiter einzeln schrittweise, bis der PC im Sketch-Code liegt
      ad_search_steps = ad_search_steps + 1;
      ad_search_pc = f[1];
      ad_search_ps = eps6;
      uint32_t now;
      RSR(234, now);                       // nach 1 s Suche: hier halten
      if (now - s_pause_t0 > 240000000) s_pause_force = 1;
      if (!s_pause_force && !(dc & 0x02) && !pc_in_sketch(f[1])) {
        step_arm_level0();
        ad_resume_pc = f[1];
        ad_resume_ps = eps6;
        return 1;
      }
      s_pause_req = 0;
      s_pause_force = 0;
      s_cont_after_step = 0;
      s_sig = 2;
    } else if (s_to_sketch && !(dc & 0x02)) {
      // Schritt aus dem Sketch heraus: weiter, bis er wieder im Sketch ist
      // (hoechstens 1 s, dann hier halten)
      uint32_t now;
      RSR(234, now);
      if (!pc_in_sketch(f[1]) && now - s_to_sketch_t0 < 240000000) {
        step_arm();
        ad_resume_pc = f[1];
        ad_resume_ps = eps6;
        return 1;
      }
      s_to_sketch = 0;
    }
    s_bp_masked = 0;
    ibreak_apply();
    if (s_cont_after_step && !(dc & 0x02)) {
      s_cont_after_step = 0;           // nur ueber den Breakpoint hinweg, weiter
      ad_resume_pc = f[1];
      ad_resume_ps = eps6;
      tick_kick();
      return 1;
    }
    s_cont_after_step = 0;
  } else if (dc & 0x02) {              // Hardware-Breakpoint
    // PC zeigt auf den Befehl am Breakpoint, er lief noch nicht
  } else if ((dc & 0x08) && insn24(f[1]) == 0x0041F0) {
    f[1] += 3;                         // break 1,15 im Code: dahinter weiter
  } else {
    adlog(8, f[1], f[20], f[2]);       // fremdes break, z. B. Double Exception
    return 0;
  }
  ad_resumed = ad_resumed + 1;
  s_ps = eps6;
  ad_stage = 2;                        // Spur: Halt beschlossen
  halt_enter();
  ad_stage = 3;                        // Spur: UART frei, gleich GDB
  gdb_session(f);
  ad_stage = 4;                        // Spur: GDB sagt weiter
  s_halted = 0;
  ad_resume_pc = f[1];
  ad_resume_ps = eps6;
  tick_kick();
  return 1;
}

// ---------------------------------------------------------------- Pause

// UART0-Interrupt auf Kern 1, nur waehrend der Sketch laeuft
static void IRAM_ATTR uart_isr(void *arg) {
  uint32_t st = uart_ll_get_intsts_mask(&UART0);
  uint32_t req = 0;
  while (uart_ll_get_rxfifo_len(&UART0)) {
    uint8_t c;
    uart_ll_read_rxfifo(&UART0, &c, 1);
    if (s_rx_mark) {                           // Eingabe fuer den Sketch
      s_rx_mark = 0;
      uint8_t next = s_rx_head + 1;
      if (next != s_rx_tail) { s_rx[s_rx_head] = c; s_rx_head = next; }
    }
    else if (c == 0x01) s_rx_mark = 1;
    else if (c == 0x03) {                      // Ctrl-C
      if (s_pause_req) s_pause_force = 1;      // zweites: sofort halten
      req = 1;
    }
    else if (c == '$') {                       // GDB verbindet neu: sofort halten
      req = 1;
      s_pause_nak = 1;
      s_pause_force = 1;
    }
  }
  uart_ll_clr_intsts_mask(&UART0, st);
  if (req && !s_pause_req) {
    ad_search_steps = 0;
    RSR(234, s_pause_t0);
    s_pause_req = 1;
    step_arm_level0();                        // nach dem Interrupt: ein Befehl, dann Halt
  }
}

// Auf dem Kern aufrufen, der debuggt wird (Kern 1, also aus setup())
void ardudebug_init(void) {
  static intr_handle_t h;
  if (h) return;
  s_debug_core = xPortGetCoreID();
  uart_ll_set_rxfifo_full_thr(&UART0, 1);
  uart_ll_clr_intsts_mask(&UART0, UART_LL_INTR_MASK);
  uart_ll_ena_intr_mask(&UART0, UART_INTR_RXFIFO_FULL);
  esp_intr_alloc(ETS_UART0_INTR_SOURCE, ESP_INTR_FLAG_IRAM | ESP_INTR_FLAG_LEVEL1,
                 uart_isr, NULL, &h);
}

// ---------------------------------------------------------------- Serial

// Ein Ausgabepaket $O<hex>#xx senden (ohne auf eine Quittung zu warten)
static void IRAM_ATTR send_O(const uint8_t *b, size_t n) {
  uint8_t sum = 'O';
  uart_putc('$');
  uart_putc('O');
  for (size_t i = 0; i < n; i++) {
    char h = hexd[b[i] >> 4], l = hexd[b[i] & 15];
    uart_putc(h);
    uart_putc(l);
    sum += (uint8_t)h + (uint8_t)l;
  }
  uart_putc('#');
  uart_putc(hexd[sum >> 4]);
  uart_putc(hexd[sum & 15]);
}

// Ausgabe des Sketches in Stuecken zu 32 Byte. Jedes Stueck geht mit
// gesperrten Interrupts raus (Kern 1 kann mitten im Paket nicht anhalten).
// Steht Kern 1 im Stub oder ist eine Pause angefordert, warten Tasks auf den
// anderen Kernen, damit nichts zwischen Pause und Halt-Meldung geraet.
// Interrupts verwerfen die Ausgabe in diesem Fall.
size_t ardudebug_write(const uint8_t *buf, size_t len) {
  size_t done = 0;
  while (done < len) {
    size_t n = len - done;
    if (n > 32) n = 32;
    for (;;) {
      uint32_t ps;
      asm volatile("rsil %0, 3" : "=a"(ps) :: "memory");
      if (__atomic_exchange_n(&s_uart_lock, 1, __ATOMIC_ACQUIRE) == 0) {
        int blocked = s_halted || (s_pause_req && xPortGetCoreID() != s_debug_core);
        if (!blocked) {
          send_O(buf + done, n);
          __atomic_store_n(&s_uart_lock, 0, __ATOMIC_RELEASE);
          asm volatile("wsr %0, ps\n rsync" :: "a"(ps) : "memory");
          break;
        }
        __atomic_store_n(&s_uart_lock, 0, __ATOMIC_RELEASE);
      }
      asm volatile("wsr %0, ps\n rsync" :: "a"(ps) : "memory");
      if (xPortInIsrContext() || xTaskGetSchedulerState() != taskSCHEDULER_RUNNING)
        return done;
      vTaskDelay(1);
    }
    done += n;
  }
  return len;
}

// Ohne Debugger gestartet (kein Kennbyte vor setup()): DebugSerial.h reicht
// dann alles an den normalen Serial0 durch, der Serielle Monitor zeigt Text.
int ardudebug_plain(void) {
  return s_plain;
}

int ardudebug_rx_available(void) {
  return (uint8_t)(s_rx_head - s_rx_tail);
}

int ardudebug_rx_peek(void) {
  if (s_rx_head == s_rx_tail) return -1;
  return s_rx[s_rx_tail];
}

int ardudebug_rx_read(void) {
  if (s_rx_head == s_rx_tail) return -1;
  uint8_t c = s_rx[s_rx_tail];
  s_rx_tail = s_rx_tail + 1;
  return c;
}

// ---------------------------------------------------------------- Start

// setup() umwickeln (--wrap=_Z5setupv), laeuft in loopTask auf Kern 1.
// Wie beim AVR: Schickt die Bridge das Kennbyte 0x02, quittiert der Stub mit
// 0x02 und haelt vor setup() an. Ohne Debugger startet der Sketch nach 20 ms.
void __real__Z5setupv(void);
void _Z4loopv(void);                                         // loop()
extern void _Z14serialEventRunv(void) __attribute__((weak));  // serialEventRun()
extern bool loopTaskWDTEnabled;                               // main.cpp

void __wrap__Z5setupv(void) {
  int seen = 0;
  int64_t t0 = esp_timer_get_time();
  while (!seen && esp_timer_get_time() - t0 < 20000) {
    while (uart_ll_get_rxfifo_len(&UART0)) {
      uint8_t c;
      uart_ll_read_rxfifo(&UART0, &c, 1);
      if (c == 0x02) seen = 1;
    }
  }
  s_plain = !seen;
  if (seen) ardudebug_init();  // ohne Debugger kein eigener UART-Interrupt
  if (seen) {
    uart_putc(0x02);             // Quittung: Stub steht vor setup()
    // Danach schneller: Die Bridge schaltet nach der Quittung ebenfalls um.
    while (!uart_ll_is_tx_idle(&UART0)) {}
    uart_ll_set_baudrate(&UART0, AD_FAST_BAUD, esp_clk_apb_freq());
    asm volatile("break 1,15");  // hier wartet der Stub auf GDB
  }
  // setup() und die Hauptschleife aus main.cpp (loopTask) auf einer Zeile,
  // wie beim AVR-Paket: Ein Schritt ueber das Ende von setup() oder loop()
  // landet mitten in dieser Zeile, GDB haelt hier nicht, sondern erst am
  // Anfang von loop(). Sonst zeigte die IDE main.cpp des esp32-Cores.
  // Kehrt nie zurueck; die Schleife von loopTask laeuft deshalb nicht.
  __real__Z5setupv(); for (;;) { if (loopTaskWDTEnabled) esp_task_wdt_reset(); _Z4loopv(); if (_Z14serialEventRunv) _Z14serialEventRunv(); }
}

// delay() umwickeln (--wrap=delay): bricht bei einer Pause sofort ab, damit
// die Pause an der Zeile nach dem delay() haelt statt erst Sekunden spaeter.
void __real_delay(uint32_t ms);

void __wrap_delay(uint32_t ms) {
  if (xTaskGetSchedulerState() != taskSCHEDULER_RUNNING || xPortInIsrContext()) {
    __real_delay(ms);
    return;
  }
  TickType_t start = xTaskGetTickCount();
  TickType_t ticks = pdMS_TO_TICKS(ms);
  while ((TickType_t)(xTaskGetTickCount() - start) < ticks) {
    if (s_pause_req) return;
    vTaskDelay(1);
  }
}

#else  // ---------------------------------------------- kein Debug-Build

// Ohne ARDUDEBUG bleibt alles beim Alten: Die Wrapper reichen nur durch,
// der Stub belegt weder UART noch Interrupt.
void __real__Z5setupv(void);
void __real_delay(uint32_t ms);

uint32_t ardudebug_break(uint32_t *f) {
  (void)f;
  return 0;  // nie unser Halt: weiter an den echten panicHandler
}

void __wrap__Z5setupv(void) { __real__Z5setupv(); }
void __wrap_delay(uint32_t ms) { __real_delay(ms); }

#endif

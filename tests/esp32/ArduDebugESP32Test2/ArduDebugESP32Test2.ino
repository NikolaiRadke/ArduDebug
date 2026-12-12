// ArduDebug ESP32 - Test 13: Board-Paket statt platform.local.txt
// Board: "ESP32 Dev Module (ArduDebug)". Kein Debug-Code im Sketch:
// Stub, Wrapper und DebugSerial bringt das Paket mit.
//   normaler Build:  Serial wie immer, Stub reicht nur durch
//   Debug-Build:     ("Fuer Debugging optimieren") Serial ueber den Debugger

#include "esp_system.h"
#include "esp_rom_sys.h"

// Spur des Stubs nach einem Absturz (panic_wrap.c im Paket)
extern "C" volatile uint32_t ad_n, ad_stage, ad_lastpc, ad_lastcause, ad_log[8][4];

static void spur_ausgeben() {
  int grund = esp_reset_reason();
  if (grund != 1 && ad_n <= 8) {
    esp_rom_printf("\n=== Spur: Reset-Grund %d, Stufe %u, letzter Panic PC=0x%08x Grund %u\n",
                   grund, ad_stage, ad_lastpc, ad_lastcause);
    for (uint32_t i = 0; i < ad_n; i++)
      esp_rom_printf("=== %u: Typ %u  0x%08x 0x%08x 0x%08x\n", i,
                     ad_log[i][0] & 0xFF, ad_log[i][1], ad_log[i][2], ad_log[i][3]);
  }
  ad_n = 0;
  ad_stage = 0;
}

volatile uint32_t zaehler = 0;
volatile uint32_t zaehler0 = 0;

void __attribute__((noinline)) arbeite() {
  zaehler++;
}

void kern0(void *) {  // zweite Task auf Kern 0, schreibt ebenfalls auf Serial
  for (;;) {
    zaehler0++;
    Serial.printf("Kern 0: %u\n", zaehler0);
    vTaskDelay(pdMS_TO_TICKS(500));
  }
}

void setup() {
  spur_ausgeben();
  Serial.begin(115200);
  Serial.println("setup() laeuft");
  xTaskCreatePinnedToCore(kern0, "kern0", 4096, NULL, 1, NULL, 0);
}

void loop() {
  for (int i = 0; i < 10; i++) arbeite();  // wenige, damit "Step over" schnell ist
  Serial.printf("Kern 1: zaehler = %u\n", zaehler);
  delay(2000);
  arbeite();  // Pause waehrend delay() sollte hier halten
}

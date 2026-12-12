# Sketch-Bereiche fuer die Pause, nur fuer GDB von Hand (mit der IDE schreibt
# die Bridge sie aus der ELF-Datei in den Stub)
set var ad_sketch_ranges[0][0] = (unsigned)&arbeite
set var ad_sketch_ranges[0][1] = (unsigned)&arbeite + 0x40
set var ad_sketch_ranges[1][0] = (unsigned)&loop
set var ad_sketch_ranges[1][1] = (unsigned)&loop + 0x100
set var ad_sketch_ranges[2][0] = (unsigned)&setup
set var ad_sketch_ranges[2][1] = (unsigned)&setup + 0x100
set var ad_sketch_count = 3
p/x ad_sketch_ranges[0]@3

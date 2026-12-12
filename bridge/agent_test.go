package main

import (
	"strings"
	"testing"
)

func TestToDebugFqbn(t *testing.T) {
	cases := map[string]string{
		"arduino:avr:uno":                      "ardudebug:avr:uno:lto=off",
		"arduino:avr:nano:cpu=atmega328":       "ardudebug:avr:nano:cpu=atmega328,lto=off",
		"ardudebug:avr:uno:lto=on":             "ardudebug:avr:uno:lto=off",
		"arduino:avr:mega:cpu=atmega2560,lto=": "ardudebug:avr:mega:cpu=atmega2560,lto=off",
		"esp32:esp32:esp32":                    "ardudebug:esp32:esp32dev",
		"esp32:esp32:esp32:PSRAM=enabled,LoopCore=0,PartitionScheme=huge_app,JTAGAdapter=default": "ardudebug:esp32:esp32dev:PSRAM=enabled,PartitionScheme=huge_app",
		"esp32:esp32:esp32:PartitionScheme=rainmaker,FlashSize=8M":                                "ardudebug:esp32:esp32dev:FlashSize=8M",
		"ardudebug:esp32:esp32dev:CPUFreq=160":                                                    "ardudebug:esp32:esp32dev:CPUFreq=160",
		"esp32:esp32:esp32s3":                                                                     "",
		"arduino:samd:mkrzero":                                                                    "",
		"":                                                                                        "",
	}
	for in, want := range cases {
		if got := toDebugFqbn(in); got != want {
			t.Errorf("toDebugFqbn(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadMIString(t *testing.T) {
	v, end := readMIString(`"a\"b\\c\n\303\244x",rest`, 0)
	if v != "a\"b\\c\näx" {
		t.Errorf("value %q", v)
	}
	if end != 20 {
		t.Errorf("end %d", end)
	}
}

func TestMiField(t *testing.T) {
	stop := `*stopped,reason="breakpoint-hit",bkptno="1",frame={addr="0x0000012a",func="loop",args=[],file="C:\\Users\\x\\sketch\\sketch.ino",fullname="C:\\Users\\x\\sketch\\sketch.ino",line="12"},thread-id="1"`
	if f, _ := miField(stop, "file"); baseName(f) != "sketch.ino" {
		t.Errorf("file %q", f)
	}
	if l, _ := miField(stop, "line"); l != "12" {
		t.Errorf("line %q", l)
	}
	// "func" must not match inside another name
	if f, _ := miField(`x={myfunc="no",func="yes"}`, "func"); f != "yes" {
		t.Errorf("func %q", f)
	}
	if _, ok := miField(stop, "missing"); ok {
		t.Error("missing field found")
	}
}

func TestMiVariables(t *testing.T) {
	body := `variables=[{name="i",type="int",value="3"},{name="arr",type="int [4]"},{name="s",arg="1",type="const char *",value="0x100 \"hi\""}]`
	var parts []string
	for _, m := range miVariable.FindAllStringSubmatchIndex(body, -1) {
		value := "{…}"
		if m[4] >= 0 {
			value, _ = readMIString(`"`+body[m[4]:m[5]]+`"`, 0)
		}
		parts = append(parts, body[m[2]:m[3]]+" = "+value)
	}
	if got := strings.Join(parts, ", "); got != `i = 3, arr = {…}, s = 0x100 "hi"` {
		t.Errorf("locals %q", got)
	}
}

func TestParseArgs(t *testing.T) {
	p := parseArgs([]string{"--break", "a.ino:1", "--break=a.ino:2", "--locals", "--print", "x,y", "--bogus"},
		[]string{"--break", "--print"}, []string{"--locals"})
	if len(p.values["--break"]) != 2 || p.values["--break"][1] != "a.ino:2" || !p.flags["--locals"] ||
		p.last("--print") != "x,y" || len(p.unknown) != 1 {
		t.Errorf("parsed %+v", p)
	}
	if clampNumber("", 15, 60) != 15 || clampNumber("99", 15, 60) != 60 || clampNumber("-3", 15, 60) != 1 {
		t.Error("clampNumber")
	}
}

func TestGarbage(t *testing.T) {
	if looksLikeGarbage("Temperatur: 21.5 °C\nÄpfel\n") {
		t.Error("readable text taken for garbage")
	}
	if !looksLikeGarbage("\x00\xff\xfe\x81abc\x90\x91\x92") {
		t.Error("garbage not found")
	}
}

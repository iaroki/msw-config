package gvariant

import (
	"reflect"
	"testing"
)

func TestParseDump(t *testing.T) {
	data := []byte(`[/]
enable-animations=false
clock-format='24h'

[desktop/input-sources]
sources=[('xkb', 'us'), ('xkb', 'ua+winkeys')]
xkb-options=@as []

[desktop/wm/keybindings]
close=['<Alt>q']
weird='a=b [c]'
`)
	got, err := ParseDump(data)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{
		"/": {"enable-animations": "false", "clock-format": "'24h'"},
		"desktop/input-sources": {
			"sources":     "[('xkb', 'us'), ('xkb', 'ua+winkeys')]",
			"xkb-options": "@as []",
		},
		"desktop/wm/keybindings": {"close": "['<Alt>q']", "weird": "'a=b [c]'"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}
}

func TestParseDumpEmpty(t *testing.T) {
	got, err := ParseDump(nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %#v, %v; want empty map", got, err)
	}
}

func TestParseDumpErrors(t *testing.T) {
	for _, in := range []string{"key=1\n", "[/]\nno-equals\n", "[/]\n=1\n"} {
		if _, err := ParseDump([]byte(in)); err == nil {
			t.Errorf("ParseDump(%q): want error", in)
		}
	}
}

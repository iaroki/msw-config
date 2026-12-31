package textedit

import (
	"regexp"
	"testing"
)

func TestBlocks(t *testing.T) {
	const body = "eval \"$(starship init bash)\"\n"
	const block = "# BEGIN msw starship\neval \"$(starship init bash)\"\n# END msw starship\n"
	cases := []struct {
		name, in, body, want string
		o                    Options
	}{
		{name: "append", in: "set -o vi\n", body: body, want: "set -o vi\n" + block},
		{name: "append without final newline", in: "set -o vi", body: body, want: "set -o vi\n" + block},
		{name: "empty file", in: "", body: body, want: block},
		{name: "body gets a final newline", in: "", body: "x", want: "# BEGIN msw starship\nx\n# END msw starship\n"},
		{name: "empty body", in: "", body: "", want: "# BEGIN msw starship\n# END msw starship\n"},
		{
			name: "update in place",
			in:   "a\n# BEGIN msw starship\nold\nlines\n# END msw starship\nb\n",
			body: "new\n",
			want: "a\n# BEGIN msw starship\nnew\n# END msw starship\nb\n",
		},
		{name: "same body", in: "a\n" + block + "b\n", body: body, want: "a\n" + block + "b\n"},
		{
			name: "comment prefix",
			in:   "{}\n",
			body: "x\ny\n",
			o:    Options{Comment: "//"},
			want: "{}\n// BEGIN msw starship\nx\ny\n// END msw starship\n",
		},
		{
			name: "crlf",
			in:   "a\r\n",
			body: "x\ny\n",
			want: "a\r\n# BEGIN msw starship\r\nx\r\ny\r\n# END msw starship\r\n",
		},
		{
			name: "begin without end is absent",
			in:   "# BEGIN msw starship\nx\n# END msw other\n",
			body: "y\n",
			want: "# BEGIN msw starship\nx\n# END msw other\n# BEGIN msw starship\ny\n# END msw starship\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := SetBlock([]byte(c.in), "starship", c.body, c.o)
			if string(out) != c.want {
				t.Fatalf("SetBlock = %q, want %q", out, c.want)
			}
			if again := SetBlock(out, "starship", c.body, c.o); string(again) != string(out) {
				t.Errorf("SetBlock again = %q", again)
			}
			got, ok := GetBlock(out, "starship", c.o)
			want := c.body
			if want != "" && want[len(want)-1] != '\n' {
				want += "\n"
			}
			if !ok || got != want {
				t.Errorf("GetBlock = %q %v, want %q", got, ok, want)
			}
		})
	}

	in := []byte("a\n# BEGIN msw one\n1\n# END msw one\n# BEGIN msw two\n2\n# END msw two\nb\n")
	if got := string(RemoveBlock(in, "one", Options{})); got != "a\n# BEGIN msw two\n2\n# END msw two\nb\n" {
		t.Errorf("RemoveBlock one = %q", got)
	}
	if got := string(RemoveBlock(in, "missing", Options{})); got != string(in) {
		t.Errorf("RemoveBlock missing = %q", got)
	}
	if got := string(RemoveBlock([]byte("a\n# BEGIN msw x\n# END msw x"), "x", Options{})); got != "a" {
		t.Errorf("RemoveBlock at end without final newline = %q", got)
	}
	if _, ok := GetBlock(in, "three", Options{}); ok {
		t.Error("GetBlock of a missing block")
	}
	if got, ok := GetBlock([]byte("# BEGIN msw x\r\na\r\n# END msw x\r\n"), "x", Options{}); !ok || got != "a\n" {
		t.Errorf("GetBlock crlf = %q", got)
	}
}

func TestLines(t *testing.T) {
	editor := regexp.MustCompile(`^export EDITOR=`)
	cases := []struct {
		name, in, line string
		match          *regexp.Regexp
		want, replaced string
		had            bool
	}{
		{name: "append", in: "a\n", line: "set -o vi", want: "a\nset -o vi\n"},
		{name: "append without final newline", in: "a", line: "set -o vi", want: "a\nset -o vi\n"},
		{name: "append to empty", in: "", line: "x", want: "x\n"},
		{name: "present", in: "set -o vi\nb\n", line: "set -o vi", want: "set -o vi\nb\n", had: true},
		{name: "not trimmed", in: "  x\n", line: "x", want: "  x\nx\n"},
		{
			name: "replace first match", in: "export EDITOR=nano\nexport EDITOR=ed\n", line: "export EDITOR=vim", match: editor,
			want: "export EDITOR=vim\nexport EDITOR=ed\n", replaced: "export EDITOR=nano",
		},
		{
			name: "match already in place", in: "export EDITOR=vim\n", line: "export EDITOR=vim", match: editor,
			want: "export EDITOR=vim\n", had: true,
		},
		{
			name: "no match appends", in: "a\n", line: "export EDITOR=vim", match: editor,
			want: "a\nexport EDITOR=vim\n",
		},
		{
			name: "crlf", in: "export EDITOR=nano\r\nb\r\n", line: "export EDITOR=vim", match: editor,
			want: "export EDITOR=vim\r\nb\r\n", replaced: "export EDITOR=nano",
		},
		{name: "crlf append", in: "a\r\n", line: "b", want: "a\r\nb\r\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, replaced, had := EnsureLine([]byte(c.in), c.line, c.match)
			if string(out) != c.want || replaced != c.replaced || had != c.had {
				t.Fatalf("EnsureLine = %q %q %v, want %q %q %v", out, replaced, had, c.want, c.replaced, c.had)
			}
			if !HasLine(out, c.line) {
				t.Error("HasLine after EnsureLine")
			}
			if again, _, had := EnsureLine(out, c.line, c.match); string(again) != string(out) || !had {
				t.Errorf("EnsureLine again = %q %v", again, had)
			}
			if c.replaced != "" {
				if back := RestoreLine(out, c.line, c.replaced); string(back) != c.in {
					t.Errorf("RestoreLine = %q, want %q", back, c.in)
				}
			}
		})
	}

	if HasLine([]byte("ab\n"), "a") {
		t.Error("HasLine matched a prefix")
	}
	if !HasLine([]byte("a\r\nb"), "b") || !HasLine([]byte("a\r\nb"), "a") {
		t.Error("HasLine crlf or last line")
	}
	removes := map[string]string{
		"a\nx\nb\nx\n": "a\nb\n",
		"a\nx":         "a",
		"a\r\nx\r\n":   "a\r\n",
		"x\n":          "",
		"a\nb\n":       "a\nb\n",
	}
	for in, want := range removes {
		if got := string(RemoveLine([]byte(in), "x")); got != want {
			t.Errorf("RemoveLine(%q) = %q, want %q", in, got, want)
		}
	}
	if got := string(RestoreLine([]byte("a\n"), "missing", "orig")); got != "a\n" {
		t.Errorf("RestoreLine of a missing line = %q", got)
	}
}

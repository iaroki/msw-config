package yamlout

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"msw/internal/ytree"
)

func TestFoldLongQuoted(t *testing.T) {
	long := "ENC[AES256_GCM,data:" + strings.Repeat("abcdEFGH0123+/=", 20) + ",iv:xyz,tag:abc==,type:str]"
	spaced := strings.Repeat("word ", 60) + "end"
	esc := strings.Repeat("a\tb\"c\\d", 40)
	root := ytree.NewMap()
	sops := ytree.NewMap()
	sops.Set("mac", ytree.NewString(long))
	root.Set("sops", sops)
	root.Set("spaced", ytree.NewString(spaced))
	list := ytree.NewSeq()
	list.Items = append(list.Items, ytree.NewString(esc))
	root.Set("list", list)
	out := Marshal(root)
	for l := range strings.SplitSeq(string(out), "\n") {
		if len(l) > MaxLine {
			t.Fatalf("line longer than %d: %q", MaxLine, l)
		}
	}
	back, err := ytree.Parse("x.yaml", out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for k, want := range map[string]string{"spaced": spaced} {
		if got := back.Get(k).Value; got != want {
			t.Fatalf("%s changed:\n%q\n%q", k, got, want)
		}
	}
	if got := back.Lookup("sops", "mac").Value; got != long {
		t.Fatalf("mac changed:\n%q\n%q", got, long)
	}
	if got := back.Get("list").Items[0].Value; got != esc {
		t.Fatalf("escaped value changed:\n%q\n%q", got, esc)
	}
	again := Marshal(back)
	if string(again) != string(out) {
		t.Fatalf("not stable:\n%s\n%s", out, again)
	}
	f, err := Format(out, FmtOptions{StyleOnly: true})
	if err != nil || string(f) != string(out) {
		t.Fatalf("fmt changed folded output (%v):\n%s", err, f)
	}
	if py, err := exec.LookPath("python3"); err == nil {
		cmd := exec.Command(py, "-c", "import sys,yaml,json; print(json.dumps(yaml.safe_load(sys.stdin)['sops']['mac']))")
		cmd.Stdin = strings.NewReader(string(out))
		if o, err := cmd.Output(); err == nil && strings.TrimSpace(string(o)) != `"`+long+`"` {
			t.Fatalf("PyYAML reads a different value: %s", o)
		}
	}
	if yl, err := exec.LookPath("yamllint"); err == nil {
		cfg, _ := filepath.Abs("../../.yamllint")
		cmd := exec.Command(yl, "-c", cfg, "-")
		cmd.Stdin = strings.NewReader(string(out))
		if o, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("yamllint: %v\n%s\n%s", err, o, out)
		}
	}
}

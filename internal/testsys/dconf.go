package testsys

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"msw/internal/gvariant"
	"msw/internal/runner"
)

// Dconf is an in-memory dconf database behind dconf dump, read, write and reset.
type Dconf struct {
	mu sync.Mutex
	// Keys maps full key paths to values in GLib's printed form; tests may seed any GVariant text.
	Keys map[string]string
	// Env, when set, is a KEY=VALUE pair every dconf command must carry, like a session bus address.
	Env    string
	Writes int
	Resets int
}

func NewDconf() *Dconf { return &Dconf{Keys: map[string]string{}} }

// Wire registers the dconf commands on a fake runner.
func (d *Dconf) Wire(f *runner.Fake) *runner.Fake {
	f.OnFunc("dconf dump", d.handle(d.dump))
	f.OnFunc("dconf read", d.handle(d.read))
	f.OnFunc("dconf write", d.handle(d.write))
	f.OnFunc("dconf reset", d.handle(d.reset))
	return f
}

func (d *Dconf) handle(fn func(args []string) (string, error)) func(runner.Cmd) (runner.Output, error) {
	return func(c runner.Cmd) (runner.Output, error) {
		if c.Sudo {
			return dconfFail(c, "dconf must run as the session user, not through sudo")
		}
		if d.Env != "" && !slices.Contains(c.Env, d.Env) {
			return dconfFail(c, "error: Cannot autolaunch D-Bus without X11 $DISPLAY")
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		out, err := fn(c.Argv[2:])
		if err != nil {
			return dconfFail(c, "error: "+err.Error())
		}
		return runner.Output{Stdout: []byte(out)}, nil
	}
}

func dconfFail(c runner.Cmd, msg string) (runner.Output, error) {
	return runner.Output{Code: 1, Stderr: []byte(msg + "\n")}, &runner.ExitError{Cmd: c.String(), Code: 1, Stderr: msg}
}

func checkDconfKey(k string) error {
	if !strings.HasPrefix(k, "/") || strings.HasSuffix(k, "/") || strings.Contains(k, "//") {
		return fmt.Errorf("%q is not a valid key", k)
	}
	return nil
}

func (d *Dconf) dump(args []string) (string, error) {
	if len(args) != 1 || !strings.HasPrefix(args[0], "/") || !strings.HasSuffix(args[0], "/") {
		return "", errors.New("dump needs a dir that begins and ends with a slash")
	}
	dir := args[0]
	secs := map[string]map[string]string{}
	for k, v := range d.Keys {
		rel, ok := strings.CutPrefix(k, dir)
		if !ok {
			continue
		}
		sec, name := "/", rel
		if i := strings.LastIndexByte(rel, '/'); i >= 0 {
			sec, name = rel[:i], rel[i+1:]
		}
		if secs[sec] == nil {
			secs[sec] = map[string]string{}
		}
		secs[sec][name] = v
	}
	names := make([]string, 0, len(secs))
	for s := range secs {
		names = append(names, s)
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i] == "/" || names[j] == "/" {
			return names[i] == "/"
		}
		return names[i] < names[j]
	})
	var b strings.Builder
	for i, s := range names {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "[%s]\n", s)
		keys := make([]string, 0, len(secs[s]))
		for k := range secs[s] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s=%s\n", k, secs[s][k])
		}
	}
	return b.String(), nil
}

func (d *Dconf) read(args []string) (string, error) {
	if len(args) != 1 {
		return "", errors.New("read needs one key")
	}
	if err := checkDconfKey(args[0]); err != nil {
		return "", err
	}
	if v, ok := d.Keys[args[0]]; ok {
		return v + "\n", nil
	}
	return "", nil
}

func (d *Dconf) write(args []string) (string, error) {
	if len(args) != 2 {
		return "", errors.New("write needs a key and a value")
	}
	if err := checkDconfKey(args[0]); err != nil {
		return "", err
	}
	v, err := GLibPrint(args[1])
	if err != nil {
		return "", err
	}
	d.Keys[args[0]] = v
	d.Writes++
	return "", nil
}

func (d *Dconf) reset(args []string) (string, error) {
	force := len(args) > 0 && args[0] == "-f"
	if force {
		args = args[1:]
	}
	if len(args) != 1 {
		return "", errors.New("reset needs one path")
	}
	p := args[0]
	if strings.HasSuffix(p, "/") {
		if !force {
			return "", errors.New("-f must be given to (recursively) reset entire dirs")
		}
		for k := range d.Keys {
			if strings.HasPrefix(k, p) {
				delete(d.Keys, k)
			}
		}
		d.Resets++
		return "", nil
	}
	if err := checkDconfKey(p); err != nil {
		return "", err
	}
	delete(d.Keys, p)
	d.Resets++
	return "", nil
}

// Get returns a key's stored value.
func (d *Dconf) Get(key string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.Keys[key]
	return v, ok
}

// Set stores a value verbatim, as if another program had written it.
func (d *Dconf) Set(key, value string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Keys[key] = value
}

// GLibPrint approximates g_variant_print(v, TRUE): types the bare text would not imply are kept, as dconf dump shows them.
func GLibPrint(s string) (string, error) {
	n, err := gvariant.NormalizeAs(s, "")
	if err != nil {
		return "", err
	}
	// GLib quotes a string that holds a single quote, and no double quote, with double quotes.
	if len(n) >= 2 && n[0] == '\'' && n[len(n)-1] == '\'' {
		body := n[1 : len(n)-1]
		if strings.Contains(body, `\'`) && !strings.Contains(body, `"`) {
			return `"` + strings.ReplaceAll(body, `\'`, `'`) + `"`, nil
		}
	}
	return n, nil
}

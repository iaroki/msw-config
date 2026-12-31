package textedit

import (
	"strings"
	"testing"
)

const logind = `#  This file is part of systemd.
#
# Entries in this file show the compile time defaults.
# See logind.conf(5) for details.

[Login]
#NAutoVTs=6
#KillUserProcesses=no
#HandleLidSwitch=suspend
#HandleLidSwitchExternalPower=suspend
#IdleAction=ignore
`

const dnf = `[main]
gpgcheck=True
installonly_limit=3
best=False
skip_if_unavailable=True
`

const pip = `; pip configuration
timeout = 15

[global]
index-url = https://pypi.org/simple
# trusted-host = example.org

[install]
	no-compile = yes
	user = false
`

func TestINI(t *testing.T) {
	runGoldens(t, INI, []golden{
		{
			name:  "commented default",
			in:    logind,
			steps: []step{set("lock", "Login", "HandleLidSwitch")},
			want:  strings.Replace(logind, "#HandleLidSwitch=suspend\n", "#HandleLidSwitch=suspend\nHandleLidSwitch=lock\n", 1),
		},
		{
			name:  "new key copies a commented key's style",
			in:    logind,
			steps: []step{set("30min", "Login", "IdleActionSec")},
			want:  logind + "IdleActionSec=30min\n",
		},
		{
			name: "dnf set existing and add",
			in:   dnf,
			steps: []step{
				set("10", "main", "max_parallel_downloads"),
				set("true", "main", "best"),
				set("3", "main", "installonly_limit"),
			},
			want: `[main]
gpgcheck=True
installonly_limit=3
best=true
skip_if_unavailable=True
max_parallel_downloads=10
`,
		},
		{
			name: "top-level keys, sections, comments",
			in:   pip,
			steps: []step{
				set("60", "timeout"),
				set("http://proxy:3128", "proxy"),
				set("https://pypi.corp/simple", "global", "index-url"),
				set("pypi.corp", "global", "trusted-host"),
				set(`" padded "`, "global", "prompt"),
				set("false", "install", "compile"),
			},
			want: `; pip configuration
timeout = 60
proxy = http://proxy:3128

[global]
index-url = https://pypi.corp/simple
# trusted-host = example.org
trusted-host = pypi.corp
prompt = " padded "

[install]
	no-compile = yes
	user = false
	compile = false
`,
		},
		{
			name:  "new section",
			in:    pip,
			steps: []step{set("10", "freeze", "timeout")},
			want:  pip + "\n[freeze]\n\ttimeout = 10\n",
		},
		{
			name:  "new section in an empty file",
			in:    "",
			steps: []step{set("1", "a", "x"), set("v", "top")},
			want:  "top = v\n[a]\nx = 1\n",
		},
		{
			name: "unset",
			in:   pip,
			steps: []step{
				unset("timeout"),
				unset("global", "index-url"),
				unset("install", "missing"),
				unset("nosection", "x"),
			},
			want: `; pip configuration

[global]
# trusted-host = example.org

[install]
	no-compile = yes
	user = false
`,
		},
		{
			name:  "ignore case keeps the file's key",
			in:    pip,
			o:     Options{IgnoreCase: true},
			steps: []step{set("https://x", "global", "INDEX-URL")},
			want:  strings.Replace(pip, "https://pypi.org/simple", "https://x", 1),
		},
		{
			name:  "last occurrence across repeated sections",
			in:    "[a]\nx = 1\n[b]\ny = 2\n[a]\nx = 3\n",
			steps: []step{set("5", "a", "x"), set("6", "a", "z")},
			want:  "[a]\nx = 1\n[b]\ny = 2\n[a]\nx = 5\nz = 6\n",
		},
		{
			name:  "comments glued to the next header stay with it",
			in:    "[a]\nx = 1\n\n# about b\n[b]\ny = 2\n",
			steps: []step{set("2", "a", "w")},
			want:  "[a]\nx = 1\nw = 2\n\n# about b\n[b]\ny = 2\n",
		},
		{
			name:  "empty value",
			in:    "[a]\nkey =\n",
			steps: []step{set("v", "a", "key")},
			want:  "[a]\nkey = v\n",
		},
		{
			name:  "colon separator",
			in:    "[a]\nkey: old\n",
			steps: []step{set("new", "a", "key"), set("1", "a", "other")},
			want:  "[a]\nkey: new\nother: 1\n",
		},
		{
			name:  "crlf",
			in:    "[a]\r\nx = 1\r\n",
			steps: []step{set("2", "a", "x"), set("3", "a", "y"), set("4", "b", "z")},
			want:  "[a]\r\nx = 2\r\ny = 3\r\n\r\n[b]\r\nz = 4\r\n",
		},
		{
			name:  "missing final newline kept on update",
			in:    "[a]\nx = 1",
			steps: []step{set("2", "a", "x")},
			want:  "[a]\nx = 2",
		},
		{
			name:  "inserted line gets a newline",
			in:    "[a]\nx = 1",
			steps: []step{set("2", "a", "y")},
			want:  "[a]\nx = 1\ny = 2\n",
		},
		{
			name:  "unset last line without final newline",
			in:    "[a]\nx = 1",
			steps: []step{unset("a", "x")},
			want:  "[a]",
		},
	})
}

func TestINIGet(t *testing.T) {
	d, err := Parse(INI, []byte(pip), Options{})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path []string
		want string
		ok   bool
	}{
		{[]string{"timeout"}, "15", true},
		{[]string{"global", "index-url"}, "https://pypi.org/simple", true},
		{[]string{"global", "trusted-host"}, "", false},
		{[]string{"install", "user"}, "false", true},
		{[]string{"install", "timeout"}, "", false},
		{[]string{"a", "b", "c"}, "", false},
	}
	for _, c := range cases {
		if got, ok := d.Get(c.path); got != c.want || ok != c.ok {
			t.Errorf("%v: got %q %v, want %q %v", c.path, got, ok, c.want, c.ok)
		}
	}
}

func TestKV(t *testing.T) {
	const grub = "GRUB_DEFAULT=0\n" +
		"GRUB_TIMEOUT_STYLE=hidden\n" +
		"GRUB_TIMEOUT=5\n" +
		"GRUB_DISTRIBUTOR=`lsb_release -i -s 2> /dev/null || echo Debian`\n" +
		"GRUB_CMDLINE_LINUX_DEFAULT=\"quiet splash\"\n" +
		"GRUB_CMDLINE_LINUX=\"\"\n" +
		"\n" +
		"# Uncomment to disable graphical terminal\n" +
		"#GRUB_TERMINAL=console\n"
	const sshd = `# This is the sshd server system-wide configuration file.

Include /etc/ssh/sshd_config.d/*.conf

#Port 22
#PermitRootLogin prohibit-password
PasswordAuthentication yes
#PermitEmptyPasswords no
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM yes
X11Forwarding yes

Match User anoncvs
	X11Forwarding no
	AllowTcpForwarding no
`
	sshdOpts := Options{Separator: " ", Occurrence: "first", InsertBefore: `^Match\s`}
	runGoldens(t, KV, []golden{
		{
			name: "grub",
			in:   grub,
			steps: []step{
				set(`"2"`, "GRUB_TIMEOUT"),
				set("console", "GRUB_TERMINAL"),
				set("false", "GRUB_DISABLE_OS_PROBER"),
				unset("GRUB_HIDDEN_TIMEOUT"),
				unset("GRUB_TIMEOUT_STYLE"),
				set(`'"quiet splash"'`, "GRUB_CMDLINE_LINUX_DEFAULT"),
			},
			want: "GRUB_DEFAULT=0\n" +
				"GRUB_TIMEOUT=2\n" +
				"GRUB_DISTRIBUTOR=`lsb_release -i -s 2> /dev/null || echo Debian`\n" +
				"GRUB_CMDLINE_LINUX_DEFAULT=\"quiet splash\"\n" +
				"GRUB_CMDLINE_LINUX=\"\"\n" +
				"\n" +
				"# Uncomment to disable graphical terminal\n" +
				"#GRUB_TERMINAL=console\n" +
				"GRUB_TERMINAL=console\n" +
				"GRUB_DISABLE_OS_PROBER=false\n",
		},
		{
			name: "sshd first occurrence and insert before Match",
			in:   sshd,
			o:    sshdOpts,
			steps: []step{
				set("no", "PasswordAuthentication"),
				set("no", "PermitRootLogin"),
				set("no", "AllowTcpForwarding"),
				set("300", "ClientAliveInterval"),
				unset("KbdInteractiveAuthentication"),
				set("yes", "X11Forwarding"),
			},
			want: `# This is the sshd server system-wide configuration file.

Include /etc/ssh/sshd_config.d/*.conf

#Port 22
#PermitRootLogin prohibit-password
PermitRootLogin no
PasswordAuthentication no
#PermitEmptyPasswords no
PasswordAuthentication no
UsePAM yes
X11Forwarding yes
AllowTcpForwarding no
ClientAliveInterval 300

Match User anoncvs
	X11Forwarding no
	AllowTcpForwarding no
`,
		},
		{
			name:  "last occurrence by default",
			in:    "A=1\nB=2\nA=3\n",
			steps: []step{set("4", "A")},
			want:  "A=1\nB=2\nA=4\n",
		},
		{
			name:  "unset removes every occurrence",
			in:    "A=1\nB=2\nA=3\n",
			steps: []step{unset("A")},
			want:  "B=2\n",
		},
		{
			name:  "spacing kept",
			in:    "key = 1\nother=2\n",
			steps: []step{set("5", "key"), set("6", "other")},
			want:  "key = 5\nother=6\n",
		},
		{
			name:  "custom separator and default style",
			in:    "",
			o:     Options{Separator: ": "},
			steps: []step{set("1", "a"), set("2", "a")},
			want:  "a: 2\n",
		},
		{
			name:  "npmrc key with colons",
			in:    "registry=https://registry.npmjs.org/\n",
			steps: []step{set("abc", "//registry.npmjs.org/:_authToken")},
			want:  "registry=https://registry.npmjs.org/\n//registry.npmjs.org/:_authToken=abc\n",
		},
		{
			name:  "ignore case",
			in:    "PasswordAuthentication yes\n",
			o:     Options{Separator: " ", IgnoreCase: true},
			steps: []step{set("no", "passwordauthentication")},
			want:  "PasswordAuthentication no\n",
		},
		{
			name:  "crlf",
			in:    "A=1\r\n",
			steps: []step{set("2", "B")},
			want:  "A=1\r\nB=2\r\n",
		},
		{
			name:  "trailing blank lines stay last",
			in:    "A=1\n\n",
			steps: []step{set("2", "B")},
			want:  "A=1\nB=2\n\n",
		},
	})

	d, err := Parse(KV, []byte(sshd), sshdOpts)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"PasswordAuthentication": "yes", "X11Forwarding": "yes", "UsePAM": "yes"} {
		if got, ok := d.Get([]string{key}); !ok || got != want {
			t.Errorf("Get %s = %q %v, want %q", key, got, ok, want)
		}
	}
	if got, ok := d.Get([]string{"AllowTcpForwarding"}); ok {
		t.Errorf("keys after insert_before must be out of scope, got %q", got)
	}
}

func TestLineDocErrors(t *testing.T) {
	cases := []struct {
		f    Format
		o    Options
		in   string
		s    step
		want string
	}{
		{INI, Options{}, "", set("1", "a", "b", "c"), "ini: path must be"},
		{KV, Options{}, "", set("1", "a", "b"), "kv: path must be a single key"},
		{INI, Options{}, "", set("[1, 2]", "a", "b"), "expected a scalar, got list"},
		{KV, Options{}, "", set(`"a\nb"`, "a"), "must not contain a newline"},
		{KV, Options{Occurrence: "middle"}, "", set("1", "a"), "occurrence must be first or last"},
		{KV, Options{InsertBefore: "("}, "", set("1", "a"), "insert_before"},
		{Text, Options{}, "", set("1", "a"), "format text has no keys"},
	}
	for _, c := range cases {
		if err := setErr(t, c.f, c.o, c.in, c.s); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %v: got %v, want %q", c.f, c.s.path, err, c.want)
		}
	}
}

package secrets

import (
	"fmt"
	"sync"
	"testing"
)

func TestRedactor(t *testing.T) {
	var r Redactor
	r.Add("")
	r.Add("  \n")
	if got := r.Redact("nothing here"); got != "nothing here" {
		t.Fatalf("empty secrets changed output: %q", got)
	}
	r.Add("hunter2")
	r.Add("abc")
	r.Add("bcdef")
	r.Add("tok-xyz\n")
	cases := map[string]string{
		"password=hunter2;":    "password=(sensitive);",
		"hunter2hunter2":       "(sensitive)",
		"xabcdefx":             "x(sensitive)x",
		"token tok-xyz end":    "token (sensitive) end",
		"multi hunter2 & abc.": "multi (sensitive) & (sensitive).",
		"clean":                "clean",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
	var nilR *Redactor
	if nilR.Redact("hunter2") != "hunter2" {
		t.Error("nil Redactor should pass text through")
	}
}

func TestRedactorMultiline(t *testing.T) {
	var r Redactor
	r.Add("-----BEGIN KEY-----\r\nMIIEvQIBADANBgkqhkiG9w0B\nab\n-----END KEY-----\n")
	cases := map[string]string{
		"stderr: MIIEvQIBADANBgkqhkiG9w0B at line 2": "stderr: (sensitive) at line 2",
		"-----END KEY-----":                          "(sensitive)",
		"ab cd":                                      "ab cd",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactorConcurrent(t *testing.T) {
	var r Redactor
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			r.Add(fmt.Sprintf("secret-%d", i))
		}()
		go func() {
			defer wg.Done()
			_ = r.Redact("secret-1 secret-2 secret-3")
		}()
	}
	wg.Wait()
	if got := r.Redact("secret-7"); got != Placeholder {
		t.Fatalf("got %q", got)
	}
}

func TestRedactURLCredentials(t *testing.T) {
	cases := map[string]string{
		"git clone https://user:p4ss@gitlab.example/repo.git":      "git clone https://user:(sensitive)@gitlab.example/repo.git",
		"https://oauth2:glpat-xyz@gitlab.com/a/b":                  "https://oauth2:(sensitive)@gitlab.com/a/b",
		"https://example.com:8443/path@x":                          "https://example.com:8443/path@x",
		"ssh://git@github.com/o/r":                                 "ssh://git@github.com/o/r",
		"fatal: https://ghp_abc123@github.com/o/r.git not found":   "fatal: https://(sensitive)@github.com/o/r.git not found",
		`curl -H "Authorization: Bearer eyJhbGciOi.x.y" https://a`: `curl -H "Authorization: Bearer (sensitive)" https://a`,
		"authorization: token ghp_abc":                             "authorization: token (sensitive)",
		"Authorization: Basic dXNlcjpwYXNz":                        "Authorization: Basic (sensitive)",
		`{"Authorization":"Bearer abc","x":1}`:                     `{"Authorization":"Bearer (sensitive)","x":1}`,
		"PRIVATE-TOKEN: glpat-123 more":                            "PRIVATE-TOKEN: (sensitive) more",
		"--header 'JOB-TOKEN: abc'":                                "--header 'JOB-TOKEN: (sensitive)'",
		"no credentials in https://example.com/a?b=c":              "no credentials in https://example.com/a?b=c",
	}
	for in, want := range cases {
		if got := RedactURLCredentials(in); got != want {
			t.Errorf("RedactURLCredentials(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

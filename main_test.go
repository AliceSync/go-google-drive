package main

import (
	"strings"
	"testing"
)

func TestCleanRemotePath(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"foo/bar.txt", "foo/bar.txt", false},
		{"/foo/bar.txt", "foo/bar.txt", false},
		{"../etc/passwd", "etc/passwd", false},
		{"a/../../b", "b", false},
		{"foo\\bar", "foo/bar", false},
		{"", "", true},
		{"   ", "", true},
		{"a/\x01/b", "", true},
	}
	for _, c := range cases {
		got, err := cleanRemotePath(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("cleanRemotePath(%q) expected error, got %q", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("cleanRemotePath(%q) error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("cleanRemotePath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestValidateProxy(t *testing.T) {
	valid := []string{
		"socks5://127.0.0.1:8090",
		"socks5h://127.0.0.1:8090",
	}
	for _, p := range valid {
		if err := validateProxy(p); err != nil {
			t.Errorf("validateProxy(%q) error: %v", p, err)
		}
	}
	invalid := []string{
		"",
		"http://127.0.0.1:8090",
		"socks5://127.0.0.1",
		"socks5://user:pass@127.0.0.1:8090",
		"socks5://127.0.0.1:0",
		"socks5://127.0.0.1:8090/path",
	}
	for _, p := range invalid {
		if err := validateProxy(p); err == nil {
			t.Errorf("validateProxy(%q) expected error", p)
		}
	}
}

func TestRedact(t *testing.T) {
	in := `{"access_token":"secret-access","refresh_token":"secret-refresh","expiry":"2026-01-01T00:00:00Z"}`
	out := redact(in)
	if strings.Contains(out, "secret-access") || strings.Contains(out, "secret-refresh") {
		t.Fatalf("redact leaked token: %s", out)
	}
	if !strings.Contains(out, "<已隐藏>") {
		t.Fatalf("redact did not mark secrets: %s", out)
	}
	if got := redact("Authorization: Bearer abc.def"); strings.Contains(got, "abc.def") {
		t.Fatalf("redact leaked bearer token: %s", got)
	}
}

func TestParseJSONObject(t *testing.T) {
	line := `Paste the following ---> {"access_token":"a","refresh_token":"r","expiry":"x"} <---End paste`
	obj, ok := parseJSONObject(line)
	if !ok {
		t.Fatal("parseJSONObject failed")
	}
	if obj["access_token"] != "a" || obj["refresh_token"] != "r" {
		t.Fatalf("unexpected object: %#v", obj)
	}
	if _, ok := parseJSONObject("not json"); ok {
		t.Fatal("parseJSONObject accepted invalid input")
	}
}

func TestHumanBytes(t *testing.T) {
	if got := humanBytes(1024); got != "1.0 KB" {
		t.Fatalf("humanBytes(1024) = %q", got)
	}
	if got := humanBytes(1024 * 1024); got != "1.0 MB" {
		t.Fatalf("humanBytes(1MiB) = %q", got)
	}
}

func TestIsHex64(t *testing.T) {
	if !isHex64(strings.Repeat("a", 64)) {
		t.Fatal("valid hex64 rejected")
	}
	if isHex64("abc") || isHex64(strings.Repeat("g", 64)) {
		t.Fatal("isHex64 accepted invalid input")
	}
}

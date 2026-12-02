package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAccountLabel(t *testing.T) {
	valid := []string{
		"个人",
		"Work",
		"backup_2026",
		"media-library",
		"家庭 共享",
		"a",
	}
	for _, label := range valid {
		if err := validateAccountLabel(label); err != nil {
			t.Errorf("validateAccountLabel(%q) error: %v", label, err)
		}
	}

	invalid := []string{
		"",
		" leading",
		"trailing ",
		"_leading",
		"-leading",
		"a/b",
		`a\b`,
		"a.b",
		"a:b",
		"a?b",
		"a*b",
		"a\x00b",
		"..",
		".",
		strings.Repeat("长", 65),
	}
	for _, label := range invalid {
		if err := validateAccountLabel(label); err == nil {
			t.Errorf("validateAccountLabel(%q) expected error", label)
		}
	}
}

func TestAccountMountPath(t *testing.T) {
	base := filepath.Join(t.TempDir(), "GoogleDrive")
	if got := accountMountPath(base, "个人"); got != filepath.Join(base, "个人") {
		t.Fatalf("accountMountPath = %q", got)
	}
}

func TestLabelExistsLocked(t *testing.T) {
	app := &App{
		accounts: []Account{
			{ID: "acct_1", Label: "个人"},
			{ID: "acct_2", Label: "工作"},
		},
	}
	if !app.labelExistsLocked("工作", "") {
		t.Fatal("existing label should be found")
	}
	if app.labelExistsLocked("工作", "acct_2") {
		t.Fatal("excluded account should not count as a duplicate")
	}
	if app.labelExistsLocked("不存在", "") {
		t.Fatal("missing label should not be found")
	}
}

func TestAccountLabelIssue(t *testing.T) {
	if issue := accountLabelIssue([]Account{{Label: "个人"}, {Label: "工作"}}); issue != "" {
		t.Fatalf("unexpected issue: %q", issue)
	}
	if issue := accountLabelIssue([]Account{{Label: "个人"}, {Label: "个人"}}); issue == "" {
		t.Fatal("duplicate labels should be reported")
	}
	if issue := accountLabelIssue([]Account{{Label: "bad/name"}}); issue == "" {
		t.Fatal("invalid labels should be reported")
	}
}

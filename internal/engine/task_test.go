package engine

import (
	"testing"

	"msw/internal/resource"
)

func TestBatchTask(t *testing.T) {
	ch := func(id, label string) *resource.Change {
		return &resource.Change{Addr: resource.Addr("packages.system", id), Action: resource.Create, Label: label}
	}
	if got := batchTask([]*resource.Change{ch("git", "install"), ch("htop", "install"), ch("vim", "install"), ch("zsh", "install"), ch("jq", "install")}); got != "packages.system: install git, htop, vim +2" {
		t.Errorf("same label: %q", got)
	}
	if got := batchTask([]*resource.Change{ch("git", "install"), ch("htop", "upgrade")}); got != "packages.system: git, htop" {
		t.Errorf("mixed labels: %q", got)
	}
	if got := batchTask([]*resource.Change{ch("git", "")}); got != "packages.system: create git" {
		t.Errorf("no label: %q", got)
	}
}

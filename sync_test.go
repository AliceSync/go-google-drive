package main

import (
	"testing"
)

func TestCompareRemoteSnapshots(t *testing.T) {
	old := map[string]remoteFileMeta{
		"a.txt": {Size: 10, ModTime: "t1"},
		"b.txt": {Size: 20, ModTime: "t2"},
		"c.txt": {Size: 30, ModTime: "t3"},
	}
	next := map[string]remoteFileMeta{
		"b.txt": {Size: 20, ModTime: "t2"},
		"d.txt": {Size: 10, ModTime: "t1"},
		"c.txt": {Size: 31, ModTime: "t4"},
	}
	changes := compareRemoteSnapshots(old, next)
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	foundMove, foundModify := false, false
	for _, ch := range changes {
		if ch.Type == "moved" && ch.OldPath == "a.txt" && ch.Path == "d.txt" {
			foundMove = true
		}
		if ch.Type == "modified" && ch.Path == "c.txt" {
			foundModify = true
		}
	}
	if !foundMove || !foundModify {
		t.Fatalf("move/modify not detected: %+v", changes)
	}
}

func TestCompareRemoteSnapshotsAddDelete(t *testing.T) {
	old := map[string]remoteFileMeta{"gone.txt": {Size: 1, ModTime: "x"}}
	next := map[string]remoteFileMeta{"new.txt": {Size: 2, ModTime: "y"}}
	changes := compareRemoteSnapshots(old, next)
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	if changes[0].Type != "deleted" || changes[1].Type != "added" {
		t.Fatalf("unexpected: %+v", changes)
	}
	if compareRemoteSnapshots(nil, next) != nil {
		t.Fatal("initial snapshot should not generate changes")
	}
}

func TestParseMountEvent(t *testing.T) {
	name, status, ok := parseMountEvent("2026/11/27 12:13:58 INFO  : small.bin: vfs cache: queuing for upload in 1s")
	if !ok || name != "small.bin" || status != "uploading" {
		t.Fatalf("queued parse: %q %q %v", name, status, ok)
	}
	name, status, ok = parseMountEvent("2026/11/27 12:13:59 INFO  : small.bin: Copied (new)")
	if !ok || name != "small.bin" || status != "done" {
		t.Fatalf("done parse: %q %q %v", name, status, ok)
	}
	name, status, ok = parseMountEvent("2026/11/27 12:13:59 INFO  : small.bin: vfs cache: upload succeeded try #1")
	if !ok || name != "small.bin" || status != "done" {
		t.Fatalf("succeeded parse: %q %q %v", name, status, ok)
	}
}

func TestFormatDurationShort(t *testing.T) {
	if got := formatDurationShort(1500 * 1000000); got != "1.5s" {
		t.Fatalf("formatDurationShort = %q", got)
	}
}

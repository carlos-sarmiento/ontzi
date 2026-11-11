package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

func TestWriteStatus(t *testing.T) {
	var b bytes.Buffer
	sum := store.Summary{ByState: map[string]int{"stopped": 1, "running": 2}, Sessions: 2, AllocatedMiB: 17408, BackupsAvailable: 3, BackupBytes: 3 << 30}
	if err := writeStatus(&b, sum, 64, 200); err != nil {
		t.Fatal(err)
	}
	want := "containers: running=2 stopped=1\nsessions with live containers: 2\nmemory pool: 17408 of 65536 MiB allocated (27%)\nbackups: 3 available, 3.0 of 200 GiB\n"
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	writeStatus(&b, store.Summary{ByState: map[string]int{}}, 64, 200)
	if !strings.HasPrefix(b.String(), "containers: none\n") {
		t.Fatalf("empty: %q", b.String())
	}
}

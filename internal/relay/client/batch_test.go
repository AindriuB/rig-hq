package client

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestItemSizeMatchesEncoding(t *testing.T) {
	for _, task := range []string{"", "a", "\n\x00\"<>&", "🌲", "\xff"} {
		it := Item{Task: task, Event: json.RawMessage(`{ "x":1 }`)}
		if itemSize(it) != len(appendItem(nil, it)) {
			t.Fatalf("%q", task)
		}
	}
}

func BenchmarkItemSize(b *testing.B) {
	it := Item{Task: "t1", Event: bytes.Repeat([]byte("x"), 65536)}
	for b.Loop() {
		itemSize(it)
	}
}

func TestReceiptSizeLimit(t *testing.T) {
	b := []byte(`{"accepted":0,"duplicates":0,"gaps":[]}`)
	b = append(b, bytes.Repeat([]byte(" "), maxResponse-len(b))...)
	if _, err := receipt(b, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := receipt(append(b, ' '), 0); err == nil {
		t.Fatal("oversized valid JSON accepted")
	}
}

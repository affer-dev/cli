package rollout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkReadFromOffsetLarge(b *testing.B) {
	dir := b.TempDir()
	p := filepath.Join(dir, "large.jsonl")

	f, err := os.Create(p)
	if err != nil {
		b.Fatal(err)
	}
	payload := strings.Repeat("x", 4096)
	rawPayload, err := json.Marshal(map[string]string{"output": payload})
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 2000; i++ {
		rec := Record{
			Ordinal:   int64(i),
			Timestamp: "2026-01-01T00:00:00Z",
			Type:      TypeEventMsg,
			Payload:   rawPayload,
		}
		line, err := json.Marshal(rec)
		if err != nil {
			b.Fatal(err)
		}
		line = append(line, '\n')
		if _, err := f.Write(line); err != nil {
			b.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		recs, _, _, err := ReadFromOffset(p, 0, 0)
		if err != nil || len(recs) != 2000 {
			b.Fatalf("ReadFromOffset = (%d, %v), want 2000", len(recs), err)
		}
	}
}

func mustMarshalLine(t *testing.T, rec Record) []byte {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func TestReadFromOffsetStreamingTornMalformedOversizedAndTruncate(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tail.jsonl")

	// 1. Multi-record streaming tail + >64 KiB valid line + partial trailing line.
	rec0 := Record{Timestamp: "2026-01-01T00:00:00Z", Ordinal: 0, Type: TypeEventMsg, Payload: json.RawMessage(`{"step":"zero"}`)}
	bigText, _ := json.Marshal(map[string]string{"big": strings.Repeat("A", 80*1024)})
	rec1 := Record{Timestamp: "2026-01-01T00:00:01Z", Ordinal: 1, Type: TypeEventMsg, Payload: bigText}
	rec2 := Record{Timestamp: "2026-01-01T00:00:02Z", Ordinal: 2, Type: TypeEventMsg, Payload: json.RawMessage(`{"step":"two"}`)}

	line0 := mustMarshalLine(t, rec0)
	line1 := mustMarshalLine(t, rec1)
	line2 := mustMarshalLine(t, rec2)
	partial := line2[:len(line2)/2] // no trailing '\n'

	var initial []byte
	initial = append(initial, line0...)
	initial = append(initial, []byte("{malformed json line\n")...)
	initial = append(initial, line1...)
	initial = append(initial, partial...)
	if err := os.WriteFile(p, initial, 0o600); err != nil {
		t.Fatal(err)
	}

	recs, nextOff, nextOrd, err := ReadFromOffset(p, -5, 0)
	if err != nil {
		t.Fatalf("ReadFromOffset initial: %v", err)
	}
	if len(recs) != 2 || recs[0].Ordinal != 0 || recs[1].Ordinal != 1 {
		t.Fatalf("initial recs = %+v, want ordinals [0, 1]", recs)
	}
	wantOff := int64(len(line0) + len("{malformed json line\n") + len(line1))
	if nextOff != wantOff {
		t.Fatalf("nextOff = %d, want %d (must not consume partial trailing line)", nextOff, wantOff)
	}
	if nextOrd != 2 {
		t.Fatalf("nextOrd = %d, want 2", nextOrd)
	}

	// Complete the partial trailing line and verify the next read picks it up cleanly.
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(line2[len(partial):]); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	recs2, nextOff2, nextOrd2, err := ReadFromOffset(p, nextOff, nextOrd)
	if err != nil {
		t.Fatalf("ReadFromOffset after completion: %v", err)
	}
	if len(recs2) != 1 || recs2[0].Ordinal != 2 {
		t.Fatalf("recs2 = %+v, want [ordinal 2]", recs2)
	}
	if nextOff2 != wantOff+int64(len(line2)) || nextOrd2 != 3 {
		t.Fatalf("nextOff2=%d nextOrd2=%d, want %d/3", nextOff2, nextOrd2, wantOff+int64(len(line2)))
	}

	// 2. Oversized line skipping without breaking offset accounting.
	prevMax := maxRolloutLineBytes
	maxRolloutLineBytes = 1024
	t.Cleanup(func() { maxRolloutLineBytes = prevMax })

	oversizedLine := append([]byte(`{"timestamp":"2026-01-01T00:00:03Z","ordinal":3,"type":"event_msg","payload":"`+strings.Repeat("Z", 70*1024)+`"}`), '\n')
	rec4 := Record{Timestamp: "2026-01-01T00:00:04Z", Ordinal: 4, Type: TypeEventMsg, Payload: json.RawMessage(`{"step":"after_oversized"}`)}
	line4 := mustMarshalLine(t, rec4)

	f, err = os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(oversizedLine); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if _, err := f.Write(line4); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	recs3, nextOff3, nextOrd3, err := ReadFromOffset(p, nextOff2, nextOrd2)
	if err != nil {
		t.Fatalf("ReadFromOffset oversized: %v", err)
	}
	if len(recs3) != 1 || recs3[0].Ordinal != 4 {
		t.Fatalf("recs3 = %+v, want [ordinal 4] (oversized skipped)", recs3)
	}
	wantOff3 := nextOff2 + int64(len(oversizedLine)+len(line4))
	if nextOff3 != wantOff3 || nextOrd3 != 5 {
		t.Fatalf("nextOff3=%d nextOrd3=%d, want %d/5", nextOff3, nextOrd3, wantOff3)
	}

	// 3. File truncation resets offset & ordinal cleanly.
	recFresh := Record{Timestamp: "2026-01-01T00:00:05Z", Ordinal: 0, Type: TypeEventMsg, Payload: json.RawMessage(`{"fresh":true}`)}
	lineFresh := mustMarshalLine(t, recFresh)
	if err := os.WriteFile(p, lineFresh, 0o600); err != nil {
		t.Fatal(err)
	}
	recsFresh, nextOffFresh, nextOrdFresh, err := ReadFromOffset(p, nextOff3, nextOrd3)
	if err != nil {
		t.Fatalf("ReadFromOffset after truncate: %v", err)
	}
	if len(recsFresh) != 1 || recsFresh[0].Ordinal != 0 || nextOffFresh != int64(len(lineFresh)) || nextOrdFresh != 1 {
		t.Fatalf("after truncate = (%+v, off=%d, ord=%d)", recsFresh, nextOffFresh, nextOrdFresh)
	}
}

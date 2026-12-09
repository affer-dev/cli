package procenv

import "testing"

func TestFilteredRemovesCredentialShapedVariables(t *testing.T) {
	got := Filtered([]string{
		"PATH=/bin",
		"OPENAI_API_KEY=secret",
		"MY_TOKEN=secret",
		"PASSPHRASE=secret",
		"NORMAL=value",
	})
	joined := ""
	for _, kv := range got {
		joined += kv + "\n"
	}
	if joined == "PATH=/bin\nNORMAL=value\n" {
		return
	}
	t.Fatalf("filtered environment mismatch: %q", joined)
}

func TestMergeAllowsExplicitConfiguredSecrets(t *testing.T) {
	got := Merge([]string{"OPENAI_API_KEY=inherited", "PATH=/bin", "REGION=base"}, map[string]string{"OPENAI_API_KEY": "explicit", "REGION": "override"})
	seen := map[string]string{}
	for _, kv := range got {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				seen[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	if seen["OPENAI_API_KEY"] != "explicit" || seen["PATH"] != "/bin" || seen["REGION"] != "override" {
		t.Fatalf("merge mismatch: %#v", seen)
	}
}

func TestMergeOverlayDeterministicOrder(t *testing.T) {
	base := []string{"PATH=/bin"}
	explicit := map[string]string{
		"ZEBRA":  "1",
		"ALPHA":  "2",
		"MIDDLE": "3",
		"BETA":   "4",
	}
	first := Merge(base, explicit)
	want := []string{"PATH=/bin", "ALPHA=2", "BETA=4", "MIDDLE=3", "ZEBRA=1"}
	for run := 0; run < 20; run++ {
		got := Merge(base, explicit)
		if len(got) != len(want) {
			t.Fatalf("run %d len=%d, want %d: %v", run, len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] || got[i] != first[i] {
				t.Fatalf("run %d non-deterministic env[%d]=%q, want %q (all=%v)", run, i, got[i], want[i], got)
			}
		}
	}
}

func TestMergePairsDeduplicatesBaseKeys(t *testing.T) {
	base := []string{"A=1", "B=first", "A=2", "C=3", "B=second"}
	overrides := []string{"C=override", "D=4"}
	got := MergePairs(base, overrides)
	want := []string{"A=2", "B=second", "C=override", "D=4"}
	if len(got) != len(want) {
		t.Fatalf("MergePairs len=%d, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("MergePairs[%d]=%q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

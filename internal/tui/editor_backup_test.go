package tui

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSplitEditorCommand(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "windows quoted path with spaces and flag",
			raw:  `"C:\Program Files\Microsoft VS Code\bin\code.cmd" --wait`,
			want: []string{`C:\Program Files\Microsoft VS Code\bin\code.cmd`, `--wait`},
		},
		{
			name: "macos quoted app bundle path with flag",
			raw:  `"/Applications/Sublime Text.app/Contents/SharedSupport/bin/subl" -w`,
			want: []string{`/Applications/Sublime Text.app/Contents/SharedSupport/bin/subl`, `-w`},
		},
		{
			name: "single quoted args",
			raw:  `'/opt/my editor/bin/ed' --title 'hello world'`,
			want: []string{`/opt/my editor/bin/ed`, `--title`, `hello world`},
		},
		{
			name: "escaped double quote inside double quotes",
			raw:  `vim -c "echo \"hi\""`,
			want: []string{`vim`, `-c`, `echo "hi"`},
		},
		{
			name: "unquoted args",
			raw:  `nvim -u NONE`,
			want: []string{`nvim`, `-u`, `NONE`},
		},
		{
			name: "empty and whitespace",
			raw:  "   \t\n  ",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := splitEditorCommand(tc.raw)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("splitEditorCommand(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestBackupProjectInstructions_BoundedRegularFile(t *testing.T) {
	dir := t.TempDir()

	// Missing file returns ("", nil).
	bak, err := backupProjectInstructions(filepath.Join(dir, "AFFER.md"))
	if err != nil || bak != "" {
		t.Fatalf("missing file = (%q, %v), want (\"\", nil)", bak, err)
	}

	// Regular file is backed up cleanly.
	valid := filepath.Join(dir, "AFFER.md")
	if err := os.WriteFile(valid, []byte("# Instructions\n"), 0o600); err != nil {
		t.Fatalf("write AFFER.md: %v", err)
	}
	bak, err = backupProjectInstructions(valid)
	if err != nil || bak != valid+".bak" {
		t.Fatalf("valid backup = (%q, %v), want (%q, nil)", bak, err, valid+".bak")
	}

	// Directory rejected as non-regular.
	sub := filepath.Join(dir, "adir")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := backupProjectInstructions(sub); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory err = %v, want not a regular file", err)
	}

	// Oversized file exceeding 4 MiB cap rejected.
	big := filepath.Join(dir, "BIG.md")
	if err := os.WriteFile(big, make([]byte, maxTUIFileReadBytes+128), 0o600); err != nil {
		t.Fatalf("write BIG.md: %v", err)
	}
	if _, err := backupProjectInstructions(big); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized err = %v, want exceeds limit error", err)
	}
}

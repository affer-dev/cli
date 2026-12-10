package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRunFlagsVerifyCmd(t *testing.T) {
	var out, errOut bytes.Buffer
	flags, code := parseRunFlags([]string{"--verify-cmd", "go test ./...", "fix bug"}, &out, &errOut)
	if code != -1 || flags == nil {
		t.Fatalf("parseRunFlags failed: code=%d err=%s", code, errOut.String())
	}
	if flags.VerifyCmd != "go test ./..." || flags.Prompt != "fix bug" {
		t.Fatalf("unexpected flags: %+v", flags)
	}

	_, code = parseRunFlags([]string{"--verify-cmd"}, &out, &errOut)
	if code != ExitUsage {
		t.Fatalf("expected ExitUsage for missing --verify-cmd value, got %d", code)
	}
}

func TestRunVerifyCmdPassAndFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "affer.json")
	cfgJSON := `{"model":"mock/m1","providers":{"mock":{"type":"openai-compatible","baseURL":"` + srv.URL + `","apiKey":"k","models":["m1"]}}}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(verifyCmd string) (int, string, string) {
		var out, errOut bytes.Buffer
		t.Chdir(tmp)
		c := New(IO{Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader("")}, []string{
			"--data-dir", dataDir,
			"--config", cfgPath,
			"run",
			"--model", "mock/m1",
			"--ephemeral",
			"--verify-cmd", verifyCmd,
			"hello",
		})
		code := c.Run()
		return code, out.String(), errOut.String()
	}

	code, stdout, stderr := run("echo ok")
	if code != ExitOK || !strings.Contains(stdout, "verify PASS") {
		t.Fatalf("expected PASS + ExitOK, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	code, stdout, stderr = run("echo bad >&2; exit 3")
	if code != ExitError || !strings.Contains(stderr, "afference verify FAIL") || !strings.Contains(stderr, "bad") {
		t.Fatalf("expected FAIL + ExitError, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

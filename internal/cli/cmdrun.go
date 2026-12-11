package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// maxPipedPromptBytes caps total piped stdin read by `afference run` so large
// streams cannot grow memory unboundedly. Kept as a var so tests can override
// it cheaply without allocating 16 MiB.
var maxPipedPromptBytes int64 = 16 << 20

// cmdRun implements `afference run`: one-shot or piped-stdin agent run.
func (c *CLI) cmdRun(args []string) int {
	flags, code := parseRunFlags(args, c.out(), c.err())
	if code >= 0 {
		return code
	}
	if flags.ConfigPath != "" && c.Config == "" {
		c.Config = flags.ConfigPath
	}
	// Piped-stdin one-shot mode: non-TTY stdin with content becomes the
	// prompt (supports plain text or stream-json input).
	if flags.Prompt == "" && (c.Stdin != nil || !isTTY(stdinOrNil())) {
		in := c.in()
		if in != nil {
			prompt, err := readPipedPrompt(in, flags.InputFormat, maxPipedPromptBytes)
			if err != nil {
				fmt.Fprintf(c.err(), "afference run: %v\n", err)
				return ExitError
			}
			flags.Prompt = prompt
		}
	}
	if flags.Prompt == "" {
		fmt.Fprintln(c.err(), "afference run: no prompt given (pass it, or pipe stdin)")
		return ExitUsage
	}
	cfg, err := c.loadConfig()
	if err != nil {
		fmt.Fprintf(c.err(), "afference: %v\n", err)
		return ExitError
	}
	_, code = c.RunOnce(context.Background(), cfg, flags)
	return code
}

func readPipedPrompt(in io.Reader, inputFormat string, maxBytes int64) (string, error) {
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	limited := &io.LimitedReader{R: in, N: maxBytes + 1}
	var sb strings.Builder
	sc := bufio.NewScanner(limited)
	maxToken := 16 << 20
	if maxBytes < int64(maxToken) {
		maxToken = int(maxBytes) + 1
	}
	initBuf := 64 * 1024
	if initBuf > maxToken {
		initBuf = maxToken
	}
	sc.Buffer(make([]byte, 0, initBuf), maxToken)
	for sc.Scan() {
		line := sc.Text()
		if inputFormat == "stream-json" {
			var obj struct {
				Prompt  string `json:"prompt"`
				Text    string `json:"text"`
				Content string `json:"content"`
			}
			if json.Unmarshal([]byte(strings.TrimSpace(line)), &obj) == nil {
				for _, s := range []string{obj.Prompt, obj.Content, obj.Text} {
					if strings.TrimSpace(s) != "" {
						if sb.Len() > 0 {
							sb.WriteByte('\n')
						}
						sb.WriteString(s)
						break
					}
				}
				continue
			}
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("read piped stdin: %w", err)
	}
	if limited.N == 0 {
		return "", fmt.Errorf("piped stdin exceeds %d-byte limit", maxBytes)
	}
	return strings.TrimSpace(sb.String()), nil
}

func stdinOrNil() *os.File { return os.Stdin }

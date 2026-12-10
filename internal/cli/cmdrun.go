package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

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
	if flags.Prompt == "" && !isTTY(stdinOrNil()) {
		in := c.in()
		if in != nil {
			var sb strings.Builder
			sc := bufio.NewScanner(in)
			sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
			for sc.Scan() {
				line := sc.Text()
				if flags.InputFormat == "stream-json" {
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
			flags.Prompt = strings.TrimSpace(sb.String())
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

func stdinOrNil() *os.File { return os.Stdin }

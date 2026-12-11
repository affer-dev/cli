package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/paths"
)

func scanFile(path string, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	return scanFileContext(context.Background(), path, re, mode, out, count, lines, headLimit, display, files, displayFull, contextLines...)
}

type fileMatchResult struct {
	matched     bool
	sourceLines []string
	lineMatches []bool
	matchCount  int
	err         error
}

// scanFileForGrep reads path and pre-filters raw UTF-8 bytes before decoding,
// CRLF normalization, or line splitting so non-matching files incur near-zero
// allocation overhead.
// patternHasLineOrTextAnchor reports whether pattern contains line or text
// boundary assertions (^, $, \A, \z). Patterns with anchors cannot use a
// whole-file re.Match(raw) pre-filter because grep matches line-by-line after
// CRLF normalization.
func patternHasLineOrTextAnchor(pattern string) bool {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return true
	}
	return regexpHasLineOrTextAnchor(parsed)
}

func regexpHasLineOrTextAnchor(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText:
		return true
	}
	for _, sub := range re.Sub {
		if regexpHasLineOrTextAnchor(sub) {
			return true
		}
	}
	return false
}

// matchAnyLineBytes pre-scans raw UTF-8 bytes line-by-line (stripping trailing
// \r before \n) without allocating string(raw) or []string, preserving exact
// single-line semantics for ^, $, \A, \z, and CRLF files.
func matchAnyLineBytes(re *regexp.Regexp, raw []byte) bool {
	rem := raw
	for len(rem) > 0 {
		idx := bytes.IndexByte(rem, '\n')
		var line []byte
		if idx < 0 {
			line = rem
			rem = nil
		} else {
			line = rem[:idx]
			rem = rem[idx+1:]
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if re.Match(line) {
			return true
		}
	}
	return false
}

func matchAnyLineString(re *regexp.Regexp, s string) bool {
	rem := s
	for len(rem) > 0 {
		idx := strings.IndexByte(rem, '\n')
		var line string
		if idx < 0 {
			line = rem
			rem = ""
		} else {
			line = rem[:idx]
			rem = rem[idx+1:]
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

func scanFileForGrep(ctx context.Context, path string, re *regexp.Regexp, litBytes []byte, anchored bool, mode string) fileMatchResult {
	data, err := readSearchFile(ctx, path)
	if err != nil {
		return fileMatchResult{err: err}
	}
	if len(data) == 0 {
		return fileMatchResult{}
	}

	var text string
	if !bytes.HasPrefix(data, []byte{0xff, 0xfe}) && !bytes.HasPrefix(data, []byte{0xfe, 0xff}) && !isBinary(data) && utf8.Valid(data) {
		raw := data
		if bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
			raw = raw[3:]
		}
		// Raw-byte pre-filter: skip decoding/splitting completely on non-matches.
		if len(litBytes) > 0 && !bytes.Contains(raw, litBytes) {
			return fileMatchResult{}
		}
		if anchored {
			if !matchAnyLineBytes(re, raw) {
				return fileMatchResult{}
			}
		} else if !re.Match(raw) {
			return fileMatchResult{}
		}
		if hasForbiddenControl(raw) {
			return fileMatchResult{}
		}
		text = string(raw)
	} else {
		decoded, _, derr := decodeFileText(data, "auto")
		if derr != nil {
			return fileMatchResult{} // binary/unsupported text is deliberately excluded
		}
		if len(litBytes) > 0 && !strings.Contains(decoded, string(litBytes)) {
			return fileMatchResult{}
		}
		if anchored {
			if !matchAnyLineString(re, decoded) {
				return fileMatchResult{}
			}
		} else if !re.MatchString(decoded) {
			return fileMatchResult{}
		}
		text = decoded
	}

	if strings.Contains(text, "\r\n") {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	sourceLines := strings.Split(text, "\n")
	if len(sourceLines) > 0 && sourceLines[len(sourceLines)-1] == "" {
		sourceLines = sourceLines[:len(sourceLines)-1]
	}

	if mode == "files" {
		for _, line := range sourceLines {
			if err := ctx.Err(); err != nil {
				return fileMatchResult{err: err}
			}
			if re.MatchString(line) {
				return fileMatchResult{matched: true}
			}
		}
		return fileMatchResult{}
	}
	if mode == "count" {
		mc := 0
		for _, line := range sourceLines {
			if err := ctx.Err(); err != nil {
				return fileMatchResult{err: err}
			}
			if re.MatchString(line) {
				mc++
			}
		}
		return fileMatchResult{matched: mc > 0, matchCount: mc}
	}

	// Evaluate single-line matches once on the worker goroutine so the
	// consumer does not re-run regex matching for matches or context windows.
	lineMatches := make([]bool, len(sourceLines))
	hasMatch := false
	for i, line := range sourceLines {
		if err := ctx.Err(); err != nil {
			return fileMatchResult{err: err}
		}
		if re.MatchString(line) {
			lineMatches[i] = true
			hasMatch = true
		}
	}
	if !hasMatch {
		return fileMatchResult{}
	}
	return fileMatchResult{matched: true, sourceLines: sourceLines, lineMatches: lineMatches}
}

func applyFileMatchResult(display string, res fileMatchResult, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, files map[string]bool, displayFull *bool, before, after int) {
	if mode == "files" {
		*count++
		files[display] = true
		return
	}
	if mode == "count" {
		*count += res.matchCount
		files[display] = true
		return
	}
	hasPrecomputed := len(res.lineMatches) == len(res.sourceLines)
	isMatch := func(idx int) bool {
		if hasPrecomputed {
			return res.lineMatches[idx]
		}
		return re.MatchString(res.sourceLines[idx])
	}
	lastPrinted := -1
	for i := range res.sourceLines {
		if isMatch(i) {
			*count++
			files[display] = true
			if *displayFull || *lines >= headLimit && i > lastPrinted {
				continue
			}
			for j := max(lastPrinted+1, i-before); j <= min(len(res.sourceLines)-1, i+after); j++ {
				match := isMatch(j)
				if match && *lines >= headLimit {
					break
				}
				value := res.sourceLines[j]
				if len(value) > 400 {
					value = utf8Prefix(value, 400) + "…"
				}
				delimiter := ":"
				if !match {
					delimiter = "-"
				}
				rendered := fmt.Sprintf("%s%s%d%s%s\n", display, delimiter, j+1, delimiter, value)
				if out.Len()+len(rendered) > maxReadBytes {
					*displayFull = true
					break
				}
				out.WriteString(rendered)
				lastPrinted = j
				if match {
					*lines++
				}
			}
		}
	}
}

func scanFileContext(ctx context.Context, path string, re *regexp.Regexp, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	return scanFileContextPre(ctx, path, re, nil, patternHasLineOrTextAnchor(re.String()), mode, out, count, lines, headLimit, display, files, displayFull, contextLines...)
}

func scanFileContextPre(ctx context.Context, path string, re *regexp.Regexp, litBytes []byte, anchored bool, mode string, out *strings.Builder, count, lines *int, headLimit int, display string, files map[string]bool, displayFull *bool, contextLines ...int) error {
	res := scanFileForGrep(ctx, path, re, litBytes, anchored, mode)
	if res.err != nil {
		return res.err
	}
	if !res.matched {
		return nil
	}
	before, after := 0, 0
	if len(contextLines) == 2 {
		before, after = contextLines[0], contextLines[1]
	}
	applyFileMatchResult(display, res, re, mode, out, count, lines, headLimit, files, displayFull, before, after)
	return nil
}

var errSearchFileTooLarge = errors.New("search file exceeds safety limit")

type searchFileTooLargeError struct {
	msg string
}

func (e *searchFileTooLargeError) Error() string { return e.msg }
func (e *searchFileTooLargeError) Unwrap() error { return errSearchFileTooLarge }

var searchReadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024)
		return &b
	},
}

// readSearchFile checks cancellation between bounded reads instead of letting a
// large local file keep an interrupted search busy until os.ReadFile finishes.
func readSearchFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxToolFileBytes {
		return nil, &searchFileTooLargeError{
			msg: fmt.Sprintf("file is %d bytes, exceeding the %d-byte safety limit; use shell commands to inspect a bounded portion", info.Size(), maxToolFileBytes),
		}
	}
	var data []byte
	if size := info.Size(); size > 0 && size <= maxToolFileBytes {
		data = make([]byte, 0, int(size))
	}
	bufPtr := searchReadBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer searchReadBufPool.Put(bufPtr)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, readErr := f.Read(buf)
		if len(data)+n > maxToolFileBytes {
			return nil, &searchFileTooLargeError{
				msg: fmt.Sprintf("file exceeds the %d-byte safety limit; use shell commands to inspect a bounded portion", maxToolFileBytes),
			}
		}
		data = append(data, buf[:n]...)
		if readErr != nil {
			if readErr == io.EOF {
				return data, ctx.Err()
			}
			return nil, readErr
		}
	}
}

type grepDirOpts struct {
	root           string
	include        string
	includeIgnored bool
	re             *regexp.Regexp
	litBytes       []byte
	anchored       bool
	mode           string
	headLimit      int
	before         int
	after          int
}

func grepDirectory(
	ctx *Context,
	searchCtx context.Context,
	opts grepDirOpts,
	out *strings.Builder,
	count *int,
	lines *int,
	files map[string]bool,
	displayFull *bool,
) (bool, int, error) {
	includePattern := ""
	if opts.include != "" {
		inc := filepath.ToSlash(opts.include)
		if strings.Contains(inc, "/") {
			includePattern = inc
		} else {
			includePattern = "**/" + inc
		}
	}
	// Bounded parallel file scanning preserving deterministic walk order.
	// Early-stop ceilings (for non-count modes) keep exact totals up to
	// 1000 matching lines / 500 matching files while stopping huge-repo
	// walks promptly once display limits are well exceeded.
	earlyLineCap := max(opts.headLimit*2+250, 1000)
	earlyFileCap := max(opts.headLimit+100, 500)
	workers := min(8, max(2, runtime.NumCPU()))

	batchCtx, cancelBatch := context.WithCancel(searchCtx)
	defer cancelBatch()

	type scanFuture struct {
		path string
		done chan struct{}
		res  fileMatchResult
	}
	sem := make(chan struct{}, workers)
	queue := make(chan *scanFuture, workers*4)
	var scanWG sync.WaitGroup

	earlyStopped := false
	skippedOversized := 0
	consumeDone := make(chan struct{})
	var consumeErr error
	go func() {
		defer close(consumeDone)
		for fut := range queue {
			<-fut.done
			if earlyStopped {
				continue
			}
			if fut.res.err != nil {
				if errors.Is(fut.res.err, errSearchFileTooLarge) {
					skippedOversized++
					continue
				}
				if errors.Is(fut.res.err, fs.ErrPermission) || errors.Is(fut.res.err, fs.ErrNotExist) {
					continue
				}
				if consumeErr == nil {
					consumeErr = fut.res.err
				}
				cancelBatch()
				continue
			}
			if !fut.res.matched {
				continue
			}
			applyFileMatchResult(fut.path, fut.res, opts.re, opts.mode, out, count, lines, opts.headLimit, files, displayFull, opts.before, opts.after)
			if opts.mode == "files" && len(files) >= earlyFileCap {
				earlyStopped = true
				cancelBatch()
			} else if opts.mode == "content" && (*lines >= opts.headLimit || *displayFull) && *count >= earlyLineCap {
				earlyStopped = true
				cancelBatch()
			}
		}
	}()

	searchErr := ctx.walker().Walk(batchCtx, paths.WalkRequest{
		Root:           opts.root,
		Policy:         ctx.compilePathPolicy(),
		Pattern:        includePattern,
		IncludeIgnored: opts.includeIgnored,
		MaxEntries:     maxWalkEntries,
	}, func(e paths.WalkEntry) error {
		if e.DirEntry.IsDir() {
			return nil
		}
		if opts.include != "" && !matchInclude(opts.include, e.Rel) {
			return nil
		}
		fut := &scanFuture{path: e.Abs, done: make(chan struct{})}
		select {
		case queue <- fut:
		case <-batchCtx.Done():
			return batchCtx.Err()
		}
		select {
		case sem <- struct{}{}:
			scanWG.Add(1)
			go func(f *scanFuture) {
				defer scanWG.Done()
				defer func() { <-sem }()
				defer close(f.done)
				f.res = scanFileForGrep(batchCtx, f.path, opts.re, opts.litBytes, opts.anchored, opts.mode)
			}(fut)
		case <-batchCtx.Done():
			close(fut.done)
			return batchCtx.Err()
		}
		return nil
	})
	close(queue)
	scanWG.Wait()
	<-consumeDone
	if earlyStopped && errors.Is(searchErr, context.Canceled) && searchCtx.Err() == nil {
		searchErr = nil
	}
	if consumeErr != nil && searchErr == nil {
		searchErr = consumeErr
	}
	return earlyStopped, skippedOversized, searchErr
}

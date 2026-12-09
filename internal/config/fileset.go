package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/schema"
)

// readBoundedRegularFile opens path, verifies it is a regular file within
// maxBytes, and reads its contents without allocating unbounded memory.
func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("read %s: not a regular file", path)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("read %s: file exceeds %d-byte limit", path, maxBytes)
	}
	if maxBytes <= 0 {
		return io.ReadAll(f)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read %s: file exceeds %d-byte limit", path, maxBytes)
	}
	return data, nil
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".affer-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		_ = os.Chmod(path, 0o600)
		backup := tmpName + ".bak"
		if berr := os.Rename(path, backup); berr == nil {
			if rerr := os.Rename(tmpName, path); rerr != nil {
				_ = os.Rename(backup, path)
				return rerr
			}
			_ = os.Remove(backup)
		} else if rerr := os.Rename(tmpName, path); rerr != nil {
			return rerr
		}
	}
	cleanup = false
	return nil
}

// WriteKey sets dotPath to value in the JSONC file at path, creating the
// file (and its parent directories) when missing. Existing files keep their
// comments, key order, and every byte outside the rewritten value.
func WriteKey(path, dotPath string, value any) error {
	if err := checkPath(dotPath); err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		doc := map[string]any{}
		segs := strings.Split(dotPath, ".")
		cur := doc
		for i, seg := range segs {
			if i == len(segs)-1 {
				cur[seg] = value
				break
			}
			next, ok := cur[seg].(map[string]any)
			if !ok {
				next = map[string]any{}
				cur[seg] = next
			}
			cur = next
		}
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		return atomicWrite(path, append(data, '\n'), 0o600)
	} else if err != nil {
		return err
	}
	return SetInFile(path, dotPath, value)
}

// SetInFile sets dotPath to value inside the JSONC file at path,
// preserving key order, indentation, unknown keys and comments on
// lines that are not rewritten. The file is rewritten atomically.
func SetInFile(path string, dotPath string, value any) error {
	if err := checkPath(dotPath); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	src := string(data)
	root, err := schema.ParseJSONC(src)
	if err != nil {
		return fmt.Errorf("parse %s: %v", path, err)
	}
	segs := strings.Split(dotPath, ".")

	// Preferred path: splice just the leaf value's source span. Every
	// other byte of the file (comments included) is untouched.
	if out, ok := spliceValue(src, root, segs, value); ok {
		if _, err := schema.ParseJSONC(out); err != nil {
			return fmt.Errorf("rewritten %s is not valid JSONC: %v", path, err)
		}
		return atomicWrite(path, []byte(out), fileModeOf(path))
	}

	// Fallback: mutate the tree (creating missing keys) and re-serialize
	// with comments re-attached from the original source.
	if !mutateNode(root, segs, value) {
		return fmt.Errorf("cannot set %q: path does not resolve to a settable location", dotPath)
	}
	out := printTree(root, annotateComments(src, root), srcHasBOM(data))
	if _, err := schema.ParseJSONC(out); err != nil {
		return fmt.Errorf("rewritten %s is not valid JSONC: %v", path, err)
	}
	return atomicWrite(path, []byte(out), fileModeOf(path))
}

func fileModeOf(path string) os.FileMode {
	if info, err := os.Stat(path); err == nil && info.Mode().Perm() != 0 {
		return info.Mode().Perm()
	}
	return 0o600
}

func srcHasBOM(data []byte) bool {
	return bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) || bytes.HasPrefix(data, []byte("\uFEFF"))
}

// spliceValue replaces the source span of the leaf node addressed by
// segs with the serialized new value. ok=false when a segment is
// missing (fall back to tree mutation).
func spliceValue(src string, root *schema.Node, segs []string, value any) (string, bool) {
	node := root
	for _, seg := range segs {
		switch node.Kind {
		case schema.KindObject:
			child, ok := node.Props[seg]
			if !ok {
				return "", false
			}
			node = child
		case schema.KindArray:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node.Items) {
				return "", false
			}
			node = node.Items[idx]
		default:
			return "", false
		}
	}
	startOff, ok := offsetAt(src, node.Line, node.Col)
	if !ok {
		return "", false
	}
	endOff, ok := valueEndOffset(src, startOff, node.Kind)
	if !ok {
		return "", false
	}
	repl, err := json.Marshal(value)
	if err != nil {
		return "", false
	}
	return src[:startOff] + string(repl) + src[endOff:], true
}

// offsetAt converts a 1-based line/column (column counts runes) into a
// byte offset.
func offsetAt(src string, line, col int) (int, bool) {
	if line < 1 || col < 1 {
		return 0, false
	}
	runes := []rune(src)
	i := 0
	if len(runes) > 0 && runes[0] == '\uFEFF' {
		i = 1
	}
	lineIdx, colIdx := 1, 1
	for ; i < len(runes); i++ {
		if lineIdx == line && colIdx == col {
			return runeToByteIndex(runes, i), true
		}
		if runes[i] == '\n' {
			lineIdx++
			colIdx = 1
		} else {
			colIdx++
		}
	}
	if lineIdx == line && colIdx == col {
		return len(src), true
	}
	return 0, false
}

// valueEndOffset scans src from the start of a value to just past its
// final character, honoring strings and comments.
func valueEndOffset(src string, start int, kind schema.NodeKind) (int, bool) {
	runes := []rune(src)
	i := byteToRuneIndex(runes, start)
	switch kind {
	case schema.KindString:
		i++ // opening quote
		for i < len(runes) {
			if runes[i] == '\\' {
				i += 2
				continue
			}
			if runes[i] == '"' {
				return runeToByteIndex(runes, i+1), true
			}
			i++
		}
		return 0, false
	case schema.KindNumber, schema.KindBool, schema.KindNull:
		for i < len(runes) {
			c := runes[i]
			if c == ',' || c == '}' || c == ']' || c == '/' || c == '\n' || c == '\r' || c == ' ' || c == '\t' {
				return runeToByteIndex(runes, i), true
			}
			i++
		}
		return runeToByteIndex(runes, i), true
	default:
		open, closeCh := '{', '}'
		if kind == schema.KindArray {
			open, closeCh = '[', ']'
		}
		depth := 0
		inStr := false
		for i < len(runes) {
			c := runes[i]
			if inStr {
				if c == '\\' {
					i += 2
					continue
				}
				if c == '"' {
					inStr = false
				}
				i++
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '/':
				if i+1 < len(runes) && runes[i+1] == '/' {
					for i < len(runes) && runes[i] != '\n' {
						i++
					}
					continue
				}
				if i+1 < len(runes) && runes[i+1] == '*' {
					i += 2
					for i+1 < len(runes) && !(runes[i] == '*' && runes[i+1] == '/') {
						i++
					}
					i += 2
					continue
				}
			case open:
				depth++
			case closeCh:
				depth--
				if depth == 0 {
					return runeToByteIndex(runes, i+1), true
				}
			}
			i++
		}
		return 0, false
	}
}

func runeByteLen(r rune) int {
	if n := utf8.RuneLen(r); n > 0 {
		return n
	}
	return utf8.RuneLen(utf8.RuneError)
}

func byteToRuneIndex(runes []rune, byteOff int) int {
	off := 0
	for i := range runes {
		if off >= byteOff {
			return i
		}
		off += runeByteLen(runes[i])
	}
	return len(runes)
}

func runeToByteIndex(runes []rune, idx int) int {
	off := 0
	for i := 0; i < idx && i < len(runes); i++ {
		off += runeByteLen(runes[i])
	}
	return off
}

// mutateNode sets segs to value inside the tree, creating missing
// intermediate objects. Returns false when the path cannot resolve.
func mutateNode(root *schema.Node, segs []string, value any) bool {
	if root == nil || (root.Kind != schema.KindObject && root.Kind != schema.KindArray) {
		return false
	}
	n := root
	for i, seg := range segs {
		last := i == len(segs)-1
		if n.Kind == schema.KindArray {
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(n.Items) {
				return false
			}
			if last {
				newNode := valueToNode(value)
				newNode.Line, newNode.Col = n.Items[idx].Line, n.Items[idx].Col
				n.Items[idx] = newNode
				return true
			}
			n = n.Items[idx]
			continue
		}
		if n.Kind != schema.KindObject {
			return false
		}
		child, exists := n.Props[seg]
		if last {
			newNode := valueToNode(value)
			if exists {
				// preserve the original key position
				newNode.Line, newNode.Col = child.Line, child.Col
			} else {
				n.Keys = append(n.Keys, seg)
			}
			n.Props[seg] = newNode
			if _, has := n.KeyPos[seg]; !has {
				n.KeyPos[seg] = schema.Pos{Line: 0, Col: 0}
			}
			return true
		}
		if !exists {
			child = &schema.Node{Kind: schema.KindObject, Keys: []string{},
				KeyPos: map[string]schema.Pos{}, Props: map[string]*schema.Node{}}
			n.Keys = append(n.Keys, seg)
			n.Props[seg] = child
			n.KeyPos[seg] = schema.Pos{Line: 0, Col: 0}
		}
		n = child
	}
	return false
}

// valueToNode converts a plain Go value into a Node tree.
func valueToNode(v any) *schema.Node {
	switch t := v.(type) {
	case nil:
		return &schema.Node{Kind: schema.KindNull}
	case string:
		return &schema.Node{Kind: schema.KindString, Str: t}
	case bool:
		return &schema.Node{Kind: schema.KindBool, Bool: t, Str: strconv.FormatBool(t)}
	case int:
		return &schema.Node{Kind: schema.KindNumber, Num: float64(t), Str: strconv.Itoa(t)}
	case int64:
		return &schema.Node{Kind: schema.KindNumber, Num: float64(t), Str: strconv.FormatInt(t, 10)}
	case float64:
		return &schema.Node{Kind: schema.KindNumber, Num: t, Str: formatNumber(t)}
	case []any:
		n := &schema.Node{Kind: schema.KindArray}
		for _, it := range t {
			n.Items = append(n.Items, valueToNode(it))
		}
		return n
	case []string:
		n := &schema.Node{Kind: schema.KindArray}
		for _, it := range t {
			n.Items = append(n.Items, valueToNode(it))
		}
		return n
	case map[string]any:
		n := &schema.Node{Kind: schema.KindObject, Keys: []string{},
			KeyPos: map[string]schema.Pos{}, Props: map[string]*schema.Node{}}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			n.Keys = append(n.Keys, k)
			n.KeyPos[k] = schema.Pos{}
			n.Props[k] = valueToNode(t[k])
		}
		return n
	case ModelRef:
		return valueToNode(map[string]any{"provider": t.Provider, "id": t.ID})
	case []int:
		n := &schema.Node{Kind: schema.KindArray}
		for _, it := range t {
			n.Items = append(n.Items, valueToNode(it))
		}
		return n
	default:
		if b, err := json.Marshal(v); err == nil {
			var decoded any
			if json.Unmarshal(b, &decoded) == nil {
				return valueToNode(decoded)
			}
		}
		return &schema.Node{Kind: schema.KindNull}
	}
}

func formatNumber(f float64) string {
	if f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

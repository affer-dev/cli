package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/fsutil"
	"github.com/affer-dev/affer/internal/schema"
)

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	data, _, err := fsutil.ReadBoundedRegularFile(path, maxBytes)
	return data, err
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	return fsutil.WriteFileAtomic(path, data, mode)
}

// KeyUpdate describes one dot-path assignment for WriteKeys.
type KeyUpdate struct {
	Key   string
	Value any
}

// applyKeyUpdate applies a single dot-path assignment to JSONC source text in
// memory, preserving comments and untouched spans whenever possible.
func applyKeyUpdate(path, src string, hasBOM bool, dotPath string, value any) (string, error) {
	root, err := schema.ParseJSONC(src)
	if err != nil {
		return "", fmt.Errorf("parse %s: %v", path, err)
	}
	segs := strings.Split(dotPath, ".")

	// Preferred path: splice just the leaf value's source span. Every
	// other byte of the file (comments included) is untouched.
	if out, ok := spliceValue(src, root, segs, value); ok {
		if _, err := schema.ParseJSONC(out); err != nil {
			return "", fmt.Errorf("rewritten %s is not valid JSONC: %v", path, err)
		}
		return out, nil
	}

	// Fallback: mutate the tree (creating missing keys) and re-serialize
	// with comments re-attached from the original source.
	if !mutateNode(root, segs, value) {
		return "", fmt.Errorf("cannot set %q: path does not resolve to a settable location", dotPath)
	}
	out := printTree(root, annotateComments(src, root), hasBOM)
	if _, err := schema.ParseJSONC(out); err != nil {
		return "", fmt.Errorf("rewritten %s is not valid JSONC: %v", path, err)
	}
	return out, nil
}

// WriteKeys applies all updates in memory, validates the resulting config
// against the config schema, and commits the final file in a single atomic
// write. If any update or validation fails, path on disk is never modified.
func WriteKeys(path string, updates ...KeyUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	for _, u := range updates {
		if err := checkPath(u.Key); err != nil {
			return err
		}
	}
	var src string
	var hasBOM bool
	mode := os.FileMode(0o600)
	data, fi, err := fsutil.ReadBoundedRegularFile(path, maxConfigFileBytes)
	if err == nil {
		src = string(data)
		hasBOM = srcHasBOM(data)
		if fi.Mode().Perm() != 0 {
			mode = fi.Mode().Perm()
		}
	} else if errors.Is(err, os.ErrNotExist) {
		src = "{}\n"
	} else {
		return fmt.Errorf("read existing config %s: %w", path, err)
	}

	for _, u := range updates {
		src, err = applyKeyUpdate(path, src, hasBOM, u.Key, u.Value)
		if err != nil {
			return err
		}
	}
	root, err := schema.ParseJSONC(src)
	if err != nil {
		return fmt.Errorf("config file no longer valid: %w", err)
	}
	if issues := validateNode(path, root); len(issues) > 0 {
		return fmt.Errorf("config file no longer valid: %w", &ValidationError{Issues: issues})
	}
	return fsutil.WriteFileAtomic(path, []byte(src), mode)
}

// WriteKey sets dotPath to value in the JSONC file at path, creating the
// file (and its parent directories) when missing. Existing files keep their
// comments, key order, and every byte outside the rewritten value.
func WriteKey(path, dotPath string, value any) error {
	if err := checkPath(dotPath); err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		out, err := applyKeyUpdate(path, "{}\n", false, dotPath, value)
		if err != nil {
			return err
		}
		return fsutil.WriteFileAtomic(path, []byte(out), 0o600)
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
	data, fi, err := fsutil.ReadBoundedRegularFile(path, maxConfigFileBytes)
	if err != nil {
		return err
	}
	out, err := applyKeyUpdate(path, string(data), srcHasBOM(data), dotPath, value)
	if err != nil {
		return err
	}
	mode := fi.Mode().Perm()
	if mode == 0 {
		mode = 0o600
	}
	return fsutil.WriteFileAtomic(path, []byte(out), mode)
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

// RemoveKey deletes a nested object key from a JSONC file while preserving all
// other text (comments, other keys) byte-for-byte. The file is rewritten
// atomically.
func RemoveKey(path string, segs []string) error {
	if len(segs) == 0 {
		return fmt.Errorf("%s: empty key path", path)
	}
	data, fi, err := fsutil.ReadBoundedRegularFile(path, maxConfigFileBytes)
	if err != nil {
		return err
	}
	mode := fi.Mode().Perm()
	if mode == 0 {
		mode = 0o600
	}
	root, err := schema.ParseJSONC(string(data))
	if err != nil {
		return fmt.Errorf("%s: %v", path, err)
	}
	node := root
	for _, seg := range segs[:len(segs)-1] {
		if node.Kind != schema.KindObject {
			return fmt.Errorf("%s: %s is not an object", path, strings.Join(segs, "."))
		}
		next, ok := node.Props[seg]
		if !ok {
			return fmt.Errorf("%s: no such key %q", path, seg)
		}
		node = next
	}
	if node.Kind != schema.KindObject {
		return fmt.Errorf("%s: %s is not an object", path, strings.Join(segs, "."))
	}
	key := segs[len(segs)-1]
	val, ok := node.Props[key]
	if !ok {
		return fmt.Errorf("%s: no such key %q", path, key)
	}
	src := string(data)
	start, ok := offsetAtLineCol(src, node.KeyPos[key].Line, node.KeyPos[key].Col)
	if !ok {
		return fmt.Errorf("%s: cannot locate key %q", path, key)
	}
	end, ok := valueEnd(src, val)
	if !ok {
		return fmt.Errorf("%s: cannot locate value end for %q", path, key)
	}
	// Swallow a following comma (and optional CRLF/LF) if present,
	// or a preceding comma if deleting the final property in an object.
	after := skipWSAndComments(src, end)
	if after < len(src) && src[after] == ',' {
		between := src[end:after]
		cut := after + 1
		for cut < len(src) && (src[cut] == ' ' || src[cut] == '\t') {
			cut++
		}
		if cut < len(src) && src[cut] == '\r' {
			cut++
		}
		if cut < len(src) && src[cut] == '\n' {
			cut++
		}
		if strings.TrimSpace(between) == "" {
			between = ""
		}
		out := src[:start] + between + src[cut:]
		if _, err := schema.ParseJSONC(out); err != nil {
			return fmt.Errorf("%s: edited JSONC invalid: %w", path, err)
		}
		return fsutil.WriteFileAtomic(path, []byte(out), mode)
	}
	trimStart := strings.TrimRight(src[:start], " \t\r\n")
	if strings.HasSuffix(trimStart, ",") {
		start = len(trimStart) - 1
	}
	out := src[:start] + src[end:]
	if _, err := schema.ParseJSONC(out); err != nil {
		return fmt.Errorf("%s: edited JSONC invalid: %w", path, err)
	}
	return fsutil.WriteFileAtomic(path, []byte(out), mode)
}

func offsetAtLineCol(src string, line, col int) (int, bool) {
	if line < 1 || col < 1 {
		return 0, false
	}
	off := 0
	curLine := 1
	for curLine < line {
		nl := strings.IndexByte(src[off:], '\n')
		if nl < 0 {
			return 0, false
		}
		off += nl + 1
		curLine++
	}
	byteOff := 0
	for i := 0; i < col-1; i++ {
		if off+byteOff >= len(src) {
			return 0, false
		}
		_, size := utf8.DecodeRuneInString(src[off+byteOff:])
		byteOff += size
	}
	if off+byteOff >= len(src) {
		return 0, false
	}
	return off + byteOff, true
}

func skipWSAndComments(src string, i int) int {
	for i < len(src) {
		switch src[i] {
		case ' ', '\t', '\r', '\n':
			i++
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				continue
			}
			if i+1 < len(src) && src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				if i+1 < len(src) {
					i += 2
				} else {
					return len(src)
				}
				continue
			}
			return i
		default:
			return i
		}
	}
	return i
}

func valueEnd(src string, n *schema.Node) (int, bool) {
	start, ok := offsetAtLineCol(src, n.Line, n.Col)
	if !ok {
		return 0, false
	}
	switch n.Kind {
	case schema.KindString:
		if start >= len(src) || src[start] != '"' {
			return 0, false
		}
		i := start + 1
		for i < len(src) {
			if src[i] == '\\' {
				i += 2
				continue
			}
			if src[i] == '"' {
				return i + 1, true
			}
			i++
		}
		return 0, false
	case schema.KindNumber, schema.KindBool, schema.KindNull:
		i := start
		for i < len(src) {
			switch src[i] {
			case ',', '}', ']', '/', '\n', '\r', ' ', '\t':
				return i, true
			}
			i++
		}
		return i, true
	default:
		open := byte('{')
		closeCh := byte('}')
		if n.Kind == schema.KindArray {
			open, closeCh = '[', ']'
		}
		if start >= len(src) || src[start] != open {
			return 0, false
		}
		depth := 0
		i := start
		inStr := false
		for i < len(src) {
			ch := src[i]
			if inStr {
				if ch == '\\' {
					i += 2
					continue
				}
				if ch == '"' {
					inStr = false
				}
				i++
				continue
			}
			if ch == '"' {
				inStr = true
				i++
				continue
			}
			if ch == '/' && i+1 < len(src) {
				if src[i+1] == '/' {
					i += 2
					for i < len(src) && src[i] != '\n' {
						i++
					}
					continue
				}
				if src[i+1] == '*' {
					i += 2
					closed := false
					for i+1 < len(src) {
						if src[i] == '*' && src[i+1] == '/' {
							i += 2
							closed = true
							break
						}
						i++
					}
					if !closed {
						return 0, false
					}
					continue
				}
			}
			if ch == open {
				depth++
			} else if ch == closeCh {
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return 0, false
	}
}

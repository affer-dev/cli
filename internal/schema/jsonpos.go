package schema

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Node is a JSONC AST node with 1-based source positions.
type Node struct {
	Kind   NodeKind
	Line   int
	Col    int
	Str    string // string / number raw / bool raw
	Num    float64
	Bool   bool
	Keys   []string         // object keys in order
	KeyPos map[string]Pos   // key positions
	Items  []*Node          // array items
	Props  map[string]*Node // object values
}

// NodeKind enumerates AST node kinds.
type NodeKind int

const (
	KindObject NodeKind = iota
	KindArray
	KindString
	KindNumber
	KindBool
	KindNull
)

// Pos is a 1-based source position.
type Pos struct{ Line, Col int }

// ParseError is a syntax error with position.
type ParseError struct {
	Line, Col int
	Msg       string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("%d:%d: %s", e.Line, e.Col, e.Msg)
}

// ParseJSONC parses JSONC (BOM, // and /* */ comments, trailing commas)
// into a Node tree with exact positions.
func ParseJSONC(src string) (*Node, error) {
	src = strings.TrimPrefix(src, "\uFEFF")
	p := &jsoncParser{src: []rune(src), line: 1, col: 1}
	if err := p.skipWS(); err != nil {
		return nil, err
	}
	n, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	if err := p.skipWS(); err != nil {
		return nil, err
	}
	if p.pos < len(p.src) {
		return nil, p.errf("unexpected trailing content")
	}
	return n, nil
}

const maxJSONCDepth = 512

type jsoncParser struct {
	src   []rune
	pos   int
	line  int
	col   int
	depth int
}

func (p *jsoncParser) errf(format string, args ...any) error {
	return &ParseError{Line: p.line, Col: p.col, Msg: fmt.Sprintf(format, args...)}
}

func (p *jsoncParser) peek() rune {
	if p.pos >= len(p.src) {
		return 0
	}
	return p.src[p.pos]
}

func (p *jsoncParser) next() rune {
	r := p.src[p.pos]
	p.pos++
	if r == '\n' {
		p.line++
		p.col = 1
	} else {
		p.col++
	}
	return r
}

func (p *jsoncParser) skipWS() error {
	for p.pos < len(p.src) {
		r := p.peek()
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			p.next()
			continue
		}
		if r == '/' && p.pos+1 < len(p.src) {
			n := p.src[p.pos+1]
			if n == '/' {
				for p.pos < len(p.src) && p.peek() != '\n' {
					p.next()
				}
				continue
			}
			if n == '*' {
				startLine, startCol := p.line, p.col
				p.next()
				p.next()
				closed := false
				for p.pos < len(p.src) {
					if p.peek() == '*' && p.pos+1 < len(p.src) && p.src[p.pos+1] == '/' {
						p.next()
						p.next()
						closed = true
						break
					}
					p.next()
				}
				if !closed {
					return &ParseError{Line: startLine, Col: startCol, Msg: "unterminated block comment"}
				}
				continue
			}
		}
		return nil
	}
	return nil
}

func (p *jsoncParser) parseValue() (*Node, error) {
	if err := p.skipWS(); err != nil {
		return nil, err
	}
	switch r := p.peek(); {
	case r == '{':
		return p.parseObject()
	case r == '[':
		return p.parseArray()
	case r == '"':
		s, err := p.parseString()
		if err != nil {
			return nil, err
		}
		return &Node{Kind: KindString, Line: s.line, Col: s.col, Str: s.val}, nil
	case r == '-' || (r >= '0' && r <= '9'):
		return p.parseNumber()
	case r == 't' || r == 'f':
		return p.parseBool()
	case r == 'n':
		return p.parseNull()
	default:
		return nil, p.errf("unexpected character %q", string(r))
	}
}

type strRes struct {
	line, col int
	val       string
}

func (p *jsoncParser) parseString() (strRes, error) {
	line, col := p.line, p.col
	p.next() // opening quote
	var b strings.Builder
	for {
		if p.pos >= len(p.src) {
			return strRes{}, p.errf("unterminated string")
		}
		r := p.next()
		switch r {
		case '"':
			return strRes{line, col, b.String()}, nil
		case '\\':
			if p.pos >= len(p.src) {
				return strRes{}, p.errf("unterminated escape")
			}
			e := p.next()
			switch e {
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case '/':
				b.WriteByte('/')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'u':
				v, err := p.readHex4()
				if err != nil {
					return strRes{}, err
				}
				for {
					if v >= 0xD800 && v <= 0xDBFF {
						if p.pos+6 <= len(p.src) && p.src[p.pos] == '\\' && p.src[p.pos+1] == 'u' {
							p.next()
							p.next()
							v2, err := p.readHex4()
							if err != nil {
								return strRes{}, err
							}
							if v2 >= 0xDC00 && v2 <= 0xDFFF {
								b.WriteRune(utf16.DecodeRune(v, v2))
								break
							}
							b.WriteRune(utf8.RuneError)
							v = v2
							continue
						}
						b.WriteRune(utf8.RuneError)
						break
					}
					if v >= 0xDC00 && v <= 0xDFFF {
						b.WriteRune(utf8.RuneError)
						break
					}
					b.WriteRune(v)
					break
				}
			default:
				return strRes{}, p.errf("bad escape \\%s", string(e))
			}
		default:
			if r < 0x20 {
				return strRes{}, p.errf("unescaped control character 0x%02x in string", r)
			}
			b.WriteRune(r)
		}
	}
}

func (p *jsoncParser) readHex4() (rune, error) {
	if p.pos+4 > len(p.src) {
		return 0, p.errf("bad unicode escape")
	}
	var v rune
	for i := 0; i < 4; i++ {
		c := p.next()
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, p.errf("bad unicode escape")
		}
		v = v*16 + d
	}
	return v, nil
}

func (p *jsoncParser) parseObject() (*Node, error) {
	p.depth++
	if p.depth > maxJSONCDepth {
		p.depth--
		return nil, p.errf("nesting depth exceeds maximum (%d)", maxJSONCDepth)
	}
	defer func() { p.depth-- }()
	line, col := p.line, p.col
	p.next() // {
	n := &Node{Kind: KindObject, Line: line, Col: col,
		Keys: []string{}, KeyPos: map[string]Pos{}, Props: map[string]*Node{}}
	if err := p.skipWS(); err != nil {
		return nil, err
	}
	if p.peek() == '}' {
		p.next()
		return n, nil
	}
	for {
		if err := p.skipWS(); err != nil {
			return nil, err
		}
		if p.peek() != '"' {
			return nil, p.errf("expected object key string")
		}
		kres, err := p.parseString()
		if err != nil {
			return nil, err
		}
		key := kres.val
		if _, exists := n.Props[key]; !exists {
			n.Keys = append(n.Keys, key)
		}
		n.KeyPos[key] = Pos{kres.line, kres.col}
		if err := p.skipWS(); err != nil {
			return nil, err
		}
		if p.peek() != ':' {
			return nil, p.errf("expected ':' after key %q", key)
		}
		p.next()
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		n.Props[key] = v
		if err := p.skipWS(); err != nil {
			return nil, err
		}
		switch p.peek() {
		case ',':
			p.next()
			if err := p.skipWS(); err != nil {
				return nil, err
			}
			if p.peek() == '}' { // trailing comma
				p.next()
				return n, nil
			}
		case '}':
			p.next()
			return n, nil
		default:
			return nil, p.errf("expected ',' or '}' in object")
		}
	}
}

func (p *jsoncParser) parseArray() (*Node, error) {
	p.depth++
	if p.depth > maxJSONCDepth {
		p.depth--
		return nil, p.errf("nesting depth exceeds maximum (%d)", maxJSONCDepth)
	}
	defer func() { p.depth-- }()
	line, col := p.line, p.col
	p.next() // [
	n := &Node{Kind: KindArray, Line: line, Col: col}
	if err := p.skipWS(); err != nil {
		return nil, err
	}
	if p.peek() == ']' {
		p.next()
		return n, nil
	}
	for {
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		n.Items = append(n.Items, v)
		if err := p.skipWS(); err != nil {
			return nil, err
		}
		switch p.peek() {
		case ',':
			p.next()
			if err := p.skipWS(); err != nil {
				return nil, err
			}
			if p.peek() == ']' { // trailing comma
				p.next()
				return n, nil
			}
		case ']':
			p.next()
			return n, nil
		default:
			return nil, p.errf("expected ',' or ']' in array")
		}
	}
}

func (p *jsoncParser) parseNumber() (*Node, error) {
	line, col := p.line, p.col
	start := p.pos
	if p.peek() == '-' {
		p.next()
	}
	if p.peek() == '0' {
		p.next()
		if r := p.peek(); r >= '0' && r <= '9' {
			return nil, p.errf("invalid number: leading zero")
		}
	} else if r := p.peek(); r >= '1' && r <= '9' {
		for r := p.peek(); r >= '0' && r <= '9'; r = p.peek() {
			p.next()
		}
	} else {
		return nil, p.errf("invalid number")
	}
	if p.peek() == '.' {
		p.next()
		if r := p.peek(); r < '0' || r > '9' {
			return nil, p.errf("invalid number: expected digit after '.'")
		}
		for r := p.peek(); r >= '0' && r <= '9'; r = p.peek() {
			p.next()
		}
	}
	if r := p.peek(); r == 'e' || r == 'E' {
		p.next()
		if s := p.peek(); s == '+' || s == '-' {
			p.next()
		}
		if r := p.peek(); r < '0' || r > '9' {
			return nil, p.errf("invalid number: expected exponent digits")
		}
		for r := p.peek(); r >= '0' && r <= '9'; r = p.peek() {
			p.next()
		}
	}
	raw := string(p.src[start:p.pos])
	num, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil, p.errf("invalid number %q", raw)
	}
	return &Node{Kind: KindNumber, Line: line, Col: col, Num: num, Str: raw}, nil
}

func (p *jsoncParser) parseBool() (*Node, error) {
	line, col := p.line, p.col
	if p.matchWord("true") {
		return &Node{Kind: KindBool, Line: line, Col: col, Bool: true, Str: "true"}, nil
	}
	if p.matchWord("false") {
		return &Node{Kind: KindBool, Line: line, Col: col, Bool: false, Str: "false"}, nil
	}
	return nil, p.errf("invalid literal")
}

func (p *jsoncParser) parseNull() (*Node, error) {
	line, col := p.line, p.col
	if p.matchWord("null") {
		return &Node{Kind: KindNull, Line: line, Col: col, Str: "null"}, nil
	}
	return nil, p.errf("invalid literal")
}

func (p *jsoncParser) matchWord(w string) bool {
	n := len(w)
	end := p.pos + n
	if end > len(p.src) {
		return false
	}
	for i := 0; i < n; i++ {
		if p.src[p.pos+i] != rune(w[i]) {
			return false
		}
	}
	if end < len(p.src) {
		nr := p.src[end]
		if (nr >= 'a' && nr <= 'z') || (nr >= 'A' && nr <= 'Z') || (nr >= '0' && nr <= '9') || nr == '_' {
			return false
		}
	}
	for i := 0; i < n; i++ {
		p.next()
	}
	return true
}

// ToValue converts a Node to plain Go values (map[string]any, []any,
// string, float64, bool, nil).
func (n *Node) ToValue() any {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case KindObject:
		m := make(map[string]any, len(n.Keys))
		for _, k := range n.Keys {
			m[k] = n.Props[k].ToValue()
		}
		return m
	case KindArray:
		out := make([]any, 0, len(n.Items))
		for _, it := range n.Items {
			out = append(out, it.ToValue())
		}
		return out
	case KindString:
		return n.Str
	case KindNumber:
		return n.Num
	case KindBool:
		return n.Bool
	}
	return nil
}

// ForbiddenKeys must never be accepted in dot-path get/set.
var ForbiddenKeys = []string{"__proto__", "prototype", "constructor"}

// IsForbiddenKey reports whether key is a prototype-pollution vector.
func IsForbiddenKey(key string) bool {
	for _, k := range ForbiddenKeys {
		if key == k {
			return true
		}
	}
	return false
}

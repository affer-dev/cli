package tools

import (
	"bytes"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/affer-dev/affer/internal/paths"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
	textunicode "golang.org/x/text/encoding/unicode"
)

type textFormat struct {
	name  string
	codec encoding.Encoding
	bom   []byte
}

func decodeFileText(raw []byte, hint string) (string, textFormat, error) {
	format := textFormat{name: "utf-8"}
	data := raw
	hint = strings.ToLower(strings.ReplaceAll(hint, "_", "-"))
	if hint == "" || hint == "auto" {
		switch {
		case bytes.HasPrefix(raw, []byte{0xff, 0xfe, 0x00, 0x00}):
			return "", textFormat{name: "utf-32le"}, fmt.Errorf("unsupported text encoding %q", "utf-32le")
		case bytes.HasPrefix(raw, []byte{0x00, 0x00, 0xfe, 0xff}):
			return "", textFormat{name: "utf-32be"}, fmt.Errorf("unsupported text encoding %q", "utf-32be")
		case bytes.HasPrefix(raw, []byte{0xff, 0xfe}):
			hint = "utf-16le"
		case bytes.HasPrefix(raw, []byte{0xfe, 0xff}):
			hint = "utf-16be"
		case utf8.Valid(raw) && !isBinary(raw):
			hint = "utf-8"
		case len(raw)%2 == 0 && len(raw) >= 2 && (raw[0] == 0 || raw[1] == 0):
			if raw[0] == 0 {
				hint = "utf-16be"
			} else {
				hint = "utf-16le"
			}
		default:
			if bytes.IndexByte(raw, 0) >= 0 {
				return "", format, fmt.Errorf("file contains binary NUL bytes; refusing to render")
			}
			hint = "windows-1252"
			candidate, _ := simplifiedchinese.GBK.NewDecoder().Bytes(raw)
			if !bytes.Contains(candidate, []byte("\uFFFD")) {
				for _, r := range string(candidate) {
					if unicode.Is(unicode.Han, r) {
						hint = "gbk"
						break
					}
				}
			}
		}
	}
	format.name = hint
	switch hint {
	case "utf8", "utf-8":
		if bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}) {
			format.bom = []byte{0xef, 0xbb, 0xbf}
			data = data[3:]
		}
		if !utf8.Valid(data) {
			return "", format, fmt.Errorf("invalid UTF-8 text; specify encoding windows-1252, gbk, utf-16le, or utf-16be")
		}
	case "utf-16le", "utf-16be":
		order := textunicode.LittleEndian
		if hint == "utf-16be" {
			order = textunicode.BigEndian
		}
		format.codec = textunicode.UTF16(order, textunicode.IgnoreBOM)
		if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
			if data[0] == 0xff && hint != "utf-16le" || data[0] == 0xfe && hint != "utf-16be" {
				return "", format, fmt.Errorf("UTF-16 BOM conflicts with encoding %s", hint)
			}
			format.bom = append([]byte(nil), data[:2]...)
			data = data[2:]
		}
		if len(data)%2 != 0 {
			return "", format, fmt.Errorf("invalid UTF-16 text: odd byte count")
		}
		unit := func(i int) uint16 {
			if hint == "utf-16be" {
				return uint16(data[i])<<8 | uint16(data[i+1])
			}
			return uint16(data[i]) | uint16(data[i+1])<<8
		}
		for i := 0; i < len(data); i += 2 {
			u := unit(i)
			if u >= 0xd800 && u <= 0xdbff {
				if i+3 >= len(data) || unit(i+2) < 0xdc00 || unit(i+2) > 0xdfff {
					return "", format, fmt.Errorf("invalid UTF-16 text: unpaired surrogate")
				}
				i += 2
			} else if u >= 0xdc00 && u <= 0xdfff {
				return "", format, fmt.Errorf("invalid UTF-16 text: unpaired surrogate")
			}
		}
	case "windows-1252", "cp1252":
		format.codec = charmap.Windows1252
	case "gbk":
		format.codec = simplifiedchinese.GBK
	default:
		return "", format, fmt.Errorf("unsupported text encoding %q", hint)
	}
	text := string(data)
	if format.codec != nil {
		decoded, err := format.codec.NewDecoder().Bytes(data)
		if err != nil {
			return "", format, err
		}
		text = string(decoded)
	}
	for _, r := range text {
		if r == 0 || unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' && r != '\f' && r != 0x1b {
			return "", format, fmt.Errorf("file contains binary control characters; refusing to render")
		}
	}
	return text, format, nil
}

func (f textFormat) encode(text string) ([]byte, error) {
	data := []byte(text)
	if f.codec != nil {
		encoded, err := f.codec.NewEncoder().Bytes(data)
		if err != nil {
			return nil, fmt.Errorf("cannot encode replacement as %s: %w", f.name, err)
		}
		data = encoded
	}
	return append(append([]byte(nil), f.bom...), data...), nil
}
func (c *Context) noteEncoding(path, name string) {
	c.noteEncodingKey(paths.CanonicalPath(path), name)
}

func (c *Context) noteEncodingKey(key, name string) {
	if c == nil {
		return
	}
	c.mtimesMu.Lock()
	defer c.mtimesMu.Unlock()
	if c.encodings == nil {
		c.encodings = map[string]string{}
	}
	c.encodings[key] = name
}

func (c *Context) fileEncoding(path string) string {
	return c.fileEncodingKey(paths.CanonicalPath(path))
}

func (c *Context) fileEncodingKey(key string) string {
	if c == nil {
		return ""
	}
	c.mtimesMu.Lock()
	defer c.mtimesMu.Unlock()
	return c.encodings[key]
}

func DecodeText(data []byte) (string, error) {
	text, _, err := decodeFileText(data, "auto")
	return text, err
}

package config

import (
	"encoding/json"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// commentGroup is a contiguous run of comment lines from the source.
type commentGroup struct {
	firstLine, lastLine int
	lines               []string // verbatim comment text, one per line
	inline              bool     // shares its first line with non-comment code
}

// nodeEntry is a serialized tree anchor: the value node plus where its
// key/item starts in the source.
type nodeEntry struct {
	node   *schema.Node
	keyLn  int
	keyCol int
}

// annotations maps value nodes to their attached comments.
type annotations struct {
	leading  map[*schema.Node][]string
	trailing map[*schema.Node][]string
	header   []string // comments before the first entry
	footer   []string // comments after the last entry
}

// annotateComments scans src for comments and attaches them to the
// nodes that follow or share their line.
func annotateComments(src string, root *schema.Node) *annotations {
	groups := scanCommentGroups(src)
	ann := &annotations{
		leading:  map[*schema.Node][]string{},
		trailing: map[*schema.Node][]string{},
	}
	if len(groups) == 0 {
		return ann
	}
	var entries []nodeEntry
	var collect func(n *schema.Node)
	collect = func(n *schema.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case schema.KindObject:
			for _, k := range n.Keys {
				v := n.Props[k]
				pos := n.KeyPos[k]
				entries = append(entries, nodeEntry{v, pos.Line, pos.Col})
				collect(v)
			}
		case schema.KindArray:
			for _, it := range n.Items {
				entries = append(entries, nodeEntry{it, it.Line, it.Col})
				collect(it)
			}
		}
	}
	collect(root)

	maxEntryLn := 0
	for _, e := range entries {
		if e.keyLn > maxEntryLn {
			maxEntryLn = e.keyLn
		}
	}

	for _, g := range groups {
		if g.inline {
			var best *nodeEntry
			for i := range entries {
				e := &entries[i]
				if e.keyLn == g.firstLine && (best == nil || e.keyCol > best.keyCol) {
					best = e
				}
			}
			if best != nil {
				ann.trailing[best.node] = g.lines
				continue
			}
		}
		var next *nodeEntry
		for i := range entries {
			e := &entries[i]
			if e.keyLn > g.lastLine && (next == nil || e.keyLn < next.keyLn) {
				next = e
			}
		}
		if next != nil {
			ann.leading[next.node] = append(ann.leading[next.node], g.lines...)
		} else if g.firstLine > maxEntryLn {
			ann.footer = append(ann.footer, g.lines...)
		} else {
			ann.header = append(ann.header, g.lines...)
		}
	}
	return ann
}

// scanCommentGroups extracts contiguous comment runs from JSONC source,
// skipping strings.
func scanCommentGroups(src string) []commentGroup {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")
	var groups []commentGroup
	inBlock := false

	for idx, raw := range lines {
		lineNo := idx + 1
		var codeSB, commentSB strings.Builder
		hasComment := false
		i := 0
		if inBlock {
			end := strings.Index(raw, "*/")
			piece := raw
			if end >= 0 {
				piece = raw[:end+2]
				inBlock = false
			}
			if len(groups) > 0 {
				g := &groups[len(groups)-1]
				g.lines = append(g.lines, strings.TrimRight(piece, " \t\r"))
				g.lastLine = lineNo
			}
			if end < 0 {
				continue
			}
			i = end + 2
		}
		code := raw
		for i < len(code) {
			c := code[i]
			if c == '"' {
				j := i + 1
				codeSB.WriteByte(c)
				for j < len(code) {
					codeSB.WriteByte(code[j])
					if code[j] == '\\' && j+1 < len(code) {
						codeSB.WriteByte(code[j+1])
						j += 2
						continue
					}
					if code[j] == '"' {
						j++
						break
					}
					j++
				}
				i = j
				continue
			}
			if c == '/' && i+1 < len(code) && code[i+1] == '/' {
				if commentSB.Len() > 0 {
					commentSB.WriteByte(' ')
				}
				commentSB.WriteString(strings.TrimRight(code[i:], " \t\r"))
				hasComment = true
				break
			}
			if c == '/' && i+1 < len(code) && code[i+1] == '*' {
				if commentSB.Len() > 0 {
					commentSB.WriteByte(' ')
				}
				hasComment = true
				end := strings.Index(code[i+2:], "*/")
				if end < 0 {
					commentSB.WriteString(code[i:])
					inBlock = true
					break
				}
				commentSB.WriteString(code[i : i+2+end+2])
				i += 2 + end + 2
				continue
			}
			codeSB.WriteByte(c)
			i++
		}
		if !hasComment {
			continue
		}
		inline := strings.TrimSpace(codeSB.String()) != ""
		if len(groups) == 0 || inline || groups[len(groups)-1].lastLine < lineNo-1 ||
			groups[len(groups)-1].inline {
			groups = append(groups, commentGroup{firstLine: lineNo, lastLine: lineNo, inline: inline})
		}
		g := &groups[len(groups)-1]
		g.inline = g.inline || inline
		g.lines = append(g.lines, strings.TrimRight(commentSB.String(), " \t\r"))
		g.lastLine = lineNo
	}
	var out []commentGroup
	for _, g := range groups {
		if len(g.lines) > 0 {
			out = append(out, g)
		}
	}
	return out
}

// printTree serializes a Node tree as JSONC with 2-space indentation,
// emitting attached comments. bom controls whether a BOM is written.
func printTree(root *schema.Node, ann *annotations, bom bool) string {
	var sb strings.Builder
	if bom {
		sb.WriteByte(0xEF)
		sb.WriteByte(0xBB)
		sb.WriteByte(0xBF)
	}
	for _, l := range ann.header {
		sb.WriteString(l)
		sb.WriteByte('\n')
	}
	printNode(&sb, root, 0, ann)
	sb.WriteByte('\n')
	for _, l := range ann.footer {
		sb.WriteString(l)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func printNode(sb *strings.Builder, n *schema.Node, indent int, ann *annotations) {
	pad := strings.Repeat("  ", indent)
	switch n.Kind {
	case schema.KindObject:
		if len(n.Keys) == 0 {
			sb.WriteString("{}")
			return
		}
		sb.WriteString("{\n")
		for i, k := range n.Keys {
			v := n.Props[k]
			for _, l := range ann.leading[v] {
				sb.WriteString(pad + "  " + l + "\n")
			}
			keyJSON, _ := json.Marshal(k)
			sb.WriteString(pad + "  " + string(keyJSON) + ": ")
			printNode(sb, v, indent+1, ann)
			if i < len(n.Keys)-1 {
				sb.WriteByte(',')
			}
			if tr, ok := ann.trailing[v]; ok && len(tr) > 0 {
				sb.WriteByte(' ')
				sb.WriteString(strings.Join(tr, " "))
			}
			sb.WriteByte('\n')
		}
		sb.WriteString(pad + "}")
	case schema.KindArray:
		if len(n.Items) == 0 {
			sb.WriteString("[]")
			return
		}
		sb.WriteString("[\n")
		for i, it := range n.Items {
			for _, l := range ann.leading[it] {
				sb.WriteString(pad + "  " + l + "\n")
			}
			sb.WriteString(pad + "  ")
			printNode(sb, it, indent+1, ann)
			if i < len(n.Items)-1 {
				sb.WriteByte(',')
			}
			if tr, ok := ann.trailing[it]; ok && len(tr) > 0 {
				sb.WriteByte(' ')
				sb.WriteString(strings.Join(tr, " "))
			}
			sb.WriteByte('\n')
		}
		sb.WriteString(pad + "]")
	default:
		sb.WriteString(nodeJSON(n))
	}
}

func nodeJSON(n *schema.Node) string {
	switch n.Kind {
	case schema.KindString:
		b, _ := json.Marshal(n.Str)
		return string(b)
	case schema.KindNumber:
		return formatNumber(n.Num)
	case schema.KindBool:
		if n.Bool {
			return "true"
		}
		return "false"
	case schema.KindNull:
		return "null"
	}
	b, err := json.Marshal(n.ToValue())
	if err != nil {
		return "null"
	}
	return string(b)
}

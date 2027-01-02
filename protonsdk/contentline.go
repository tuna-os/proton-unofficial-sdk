package protonsdk

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// vCard (RFC 6350) and iCalendar (RFC 5545) share one line format. This is
// the little of it the SDK needs: lines are split into their parts and
// joined again, and a value or a parameter is never interpreted or
// re-escaped, so what the SDK does not understand passes through unchanged.
// go-vcard cannot do that: it drops lines it cannot parse and re-escapes
// the values of those it can.

// contentLine is one logical line, [group.]NAME[;params]:value.
type contentLine struct {
	group string
	// name is upper case.
	name string
	// params is everything between the name and the colon, with its leading
	// semicolon; empty when there is none.
	params string
	value  string
	// broken: this is not a content line. All of its text is in params then,
	// except for the name and the group of a setting of an address.
	broken bool
	// raw is the line as it was read, folds and all, without its last line
	// break. It is written again for as long as it says the same as the
	// other fields.
	raw string
}

// isLong reports whether a physical line of raw is longer than the formats
// want it.
func (l contentLine) isLong() bool {
	for physical := range strings.SplitSeq(l.raw, "\r\n") {
		if len(physical) > foldAt {
			return true
		}
	}
	return false
}

func (l contentLine) String() string {
	text := l.name + l.params
	if !l.broken {
		text += ":" + l.value
	}
	if l.group != "" {
		text = l.group + "." + text
	}
	return text
}

// maxContentLines bounds what one card or event may hold.
const maxContentLines = 20_000

// parseContentLines unfolds text and splits its lines. Control characters
// and invalid UTF-8 are removed. malformed counts the lines that are not
// content lines; they are left out. ok is false when there are too many
// lines to take.
func parseContentLines(text string) (lines []contentLine, malformed int, ok bool) {
	all, ok := splitContentLines(text)
	lines = slices.DeleteFunc(all, func(line contentLine) bool { return line.broken })
	return lines, len(all) - len(lines), ok
}

// splitContentLines is parseContentLines with the broken lines kept in their
// places.
func splitContentLines(text string) ([]contentLine, bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var logical []*strings.Builder
	afterBlank := false
	for physical := range strings.SplitSeq(text, "\n") {
		if physical == "" {
			afterBlank = true
			continue
		}
		isFold := strings.HasPrefix(physical, " ") || strings.HasPrefix(physical, "\t")
		if isFold && len(logical) > 0 && !afterBlank {
			logical[len(logical)-1].WriteString("\r\n" + physical)
			continue
		}
		if strings.TrimSpace(physical) == "" {
			continue
		}
		afterBlank = false
		if len(logical) == maxContentLines {
			return nil, false
		}
		line := &strings.Builder{}
		line.WriteString(physical)
		logical = append(logical, line)
	}
	lines := make([]contentLine, 0, len(logical))
	for _, builder := range logical {
		raw := builder.String()
		text := unfold(raw)
		cleaned := cleanText(text)
		if strings.TrimSpace(cleaned) == "" {
			continue
		}
		// White space that is left here folds onto nothing.
		line := parseContentLine(strings.TrimLeft(cleaned, " \t"))
		// A fold inside a character, a control character, or white space
		// before the first line cannot be repeated.
		if cleaned == text && utf8.ValidString(raw) && raw[0] != ' ' && raw[0] != '\t' {
			line.raw = raw
		}
		lines = append(lines, line)
	}
	return lines, true
}

// unfold joins the physical lines of raw, each fold being a line break and
// one space or tab.
func unfold(raw string) string {
	return strings.NewReplacer("\r\n ", "", "\r\n\t", "").Replace(raw)
}

func cleanText(text string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, "\uFFFD"))
}

func parseContentLine(text string) contentLine {
	broken := contentLine{params: text, broken: true}
	end := strings.IndexAny(text, ";:")
	if end < 0 {
		return broken
	}
	var line contentLine
	name := text[:end]
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		line.group, name = name[:dot], name[dot+1:]
		if !isToken(line.group) {
			return broken
		}
	}
	if !isToken(name) {
		return broken
	}
	line.name = strings.ToUpper(name)
	quoted := false
	for i := end; i < len(text); i++ {
		switch text[i] {
		case '"':
			quoted = !quoted
		case ':':
			if !quoted {
				line.params, line.value = text[end:i], text[i+1:]
				return line
			}
		}
	}
	if !isKeySetting(line.name) {
		return broken
	}
	// It has to stay with its address, readable or not.
	line.params, line.broken = text[end:], true
	return line
}

// isToken: the characters of a property name or a group.
func isToken(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// param is the value of the first parameter called name (upper case),
// unquoted, "" when there is none.
func (l contentLine) param(name string) string {
	for _, param := range splitParams(l.params) {
		key, value, _ := strings.Cut(param, "=")
		if strings.EqualFold(key, name) {
			return strings.Trim(value, `"`)
		}
	}
	return ""
}

// withParam is the line with every parameter called name replaced by one
// that has value; "" removes it.
func (l contentLine) withParam(name, value string) contentLine {
	var kept strings.Builder
	for _, param := range splitParams(l.params) {
		if key, _, _ := strings.Cut(param, "="); !strings.EqualFold(key, name) {
			kept.WriteString(";" + param)
		}
	}
	if value != "" {
		kept.WriteString(";" + name + "=" + value)
	}
	l.params = kept.String()
	return l
}

func splitParams(params string) []string {
	var out []string
	quoted, start := false, 1
	for i := 1; i <= len(params); i++ {
		if i == len(params) || params[i] == ';' && !quoted {
			if i > start {
				out = append(out, params[start:i])
			}
			start = i + 1
			continue
		}
		if params[i] == '"' {
			quoted = !quoted
		}
	}
	return out
}

// The formats fold lines longer than this many octets.
const foldAt = 75

// verbatim returns the line as it was read, or "" when it was changed since
// or cannot be repeated as it was.
func (l contentLine) verbatim() string {
	if l.raw == "" {
		return ""
	}
	read := parseContentLine(unfold(l.raw))
	read.raw = l.raw
	if read != l {
		return ""
	}
	return l.raw
}

// writeContentLine appends the line with its CRLF: as it was read, or folded
// if it was changed or made here. A fold never leaves white space at the end
// of a physical line and no line ends in white space: Proton's clients sign
// a card without such white space, so the signature holds whether or not a
// reader removes it. A line that was read with such white space is folded
// anew for the same reason.
func writeContentLine(out *strings.Builder, line contentLine) {
	if raw := line.verbatim(); raw != "" && trimLineEnds(raw) == strings.ReplaceAll(raw, "\r\n", "\n") {
		out.WriteString(raw + "\r\n")
		return
	}
	text := strings.TrimRight(line.String(), " \t")
	limit := foldAt
	for len(text) > limit {
		cut := limit
		for cut > 1 && (!utf8.RuneStart(text[cut]) || text[cut-1] == ' ' || text[cut-1] == '\t') {
			cut--
		}
		if cut == 1 {
			// Nothing but white space to fold at: keep the line whole.
			break
		}
		out.WriteString(text[:cut] + "\r\n ")
		text = text[cut:]
		limit = foldAt - 1
	}
	out.WriteString(text + "\r\n")
}

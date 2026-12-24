package orca

import (
	"regexp"
	"strings"
)

// Orca renders ::orca-visual{file="..." title="..."} inline. Chat platforms
// cannot, so replies carry a short readable note in its place.
const (
	visualName       = "::orca-visual"
	visualOnlyNotice = "（图表请在 Orca 端查看）"
)

var (
	fenceRe       = regexp.MustCompile("^(?:[ \\t]|>|[-*+][ \\t]|\\d+[.)][ \\t])*(`{3,}|~{3,})(.*)$")
	emptyPrefixRe = regexp.MustCompile(`^(?:[ \t]|>|[-*+][ \t]|\d+[.)][ \t])*$`)
	attrNameRe    = regexp.MustCompile(`^[A-Za-z_][\w:.-]*`)
)

// cleanOrcaVisuals rewrites every directive outside Markdown code. Text
// without a directive is returned unchanged.
func cleanOrcaVisuals(text string) string { return rewriteVisuals(text, false) }

// cleanOrcaVisualDraft is for a message that may still grow. It withholds a
// trailing directive until its closing brace has arrived.
func cleanOrcaVisualDraft(text string) string { return rewriteVisuals(text, true) }

// visualReplyText is the deliverable form of a complete reply. A reply made
// up only of untitled visuals must not turn into an empty response.
func visualReplyText(text string) string {
	out := cleanOrcaVisuals(text)
	if strings.TrimSpace(out) == "" && strings.TrimSpace(text) != "" {
		return visualOnlyNotice
	}
	return out
}

func rewriteVisuals(s string, draft bool) string {
	if draft {
		s = s[:len(s)-partialVisual(s)]
	}
	if !strings.Contains(s, visualName) {
		return s
	}
	var out strings.Builder
	fence := "" // opening marker while inside a fenced block
	for i := 0; i < len(s); {
		if i == 0 || s[i-1] == '\n' {
			line := lineAt(s, i)
			m := fenceRe.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
			verbatim := fence != ""
			switch {
			case m == nil:
			case fence == "" && (m[1][0] == '~' || !strings.Contains(m[2], "`")):
				fence, verbatim = m[1], true
			case fence != "" && m[1][0] == fence[0] && len(m[1]) >= len(fence) && strings.TrimSpace(m[2]) == "":
				fence = ""
			}
			if verbatim {
				out.WriteString(line)
				i += len(line)
				continue
			}
		}
		if s[i] == '`' {
			n := codeSpan(s[i:])
			out.WriteString(s[i : i+n])
			i += n
			continue
		}
		n, title, complete := parseVisual(s[i:])
		if n == 0 {
			out.WriteByte(s[i])
			i++
			continue
		}
		if draft && !complete {
			break
		}
		i += n
		if title != "" {
			out.WriteString("（图表「" + title + "」请在 Orca 端查看）")
			continue
		}
		i = dropVisual(&out, s, i)
	}
	return out.String()
}

// dropVisual closes the gap left by an untitled directive ending at i, and
// returns where to resume. Blank lines elsewhere are left alone.
func dropVisual(out *strings.Builder, s string, i int) int {
	rest := lineAt(s, i)
	indent := len(rest) - len(strings.TrimLeft(rest, " \t"))
	kept := out.String()
	setOut := func(text string) {
		out.Reset()
		out.WriteString(text)
	}
	if strings.TrimSpace(rest) != "" {
		if kept == "" || strings.IndexByte(" \t\n", kept[len(kept)-1]) >= 0 {
			i += indent
		}
		return i
	}
	lineStart := strings.LastIndexByte(kept, '\n') + 1
	if !emptyPrefixRe.MatchString(kept[lineStart:]) {
		setOut(strings.TrimRight(kept, " \t"))
		if strings.TrimSpace(s[i:]) == "" {
			return len(s)
		}
		return i + indent
	}
	// The directive had the line to itself: remove the line.
	kept = kept[:lineStart]
	i += len(rest)
	if strings.TrimSpace(s[i:]) == "" {
		setOut(strings.TrimRight(kept, " \t\r\n"))
		return len(s)
	}
	setOut(kept)
	prev := strings.TrimSuffix(kept, "\n")
	if strings.TrimSpace(prev[strings.LastIndexByte(prev, '\n')+1:]) == "" {
		for line := lineAt(s, i); strings.TrimSpace(line) == ""; line = lineAt(s, i) {
			i += len(line)
		}
	}
	return i
}

// lineAt returns the rest of the line at i, including its newline.
func lineAt(s string, i int) string {
	if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
		return s[i : i+n+1]
	}
	return s[i:]
}

// codeSpan returns the length of the inline code span opening s, or of the
// bare backtick run if nothing on the line closes it.
func codeSpan(s string) int {
	run := func(i int) int {
		n := 0
		for i+n < len(s) && s[i+n] == '`' {
			n++
		}
		return n
	}
	open := run(0)
	for i := open; i < len(s) && s[i] != '\n'; {
		n := run(i)
		if n == open {
			return i + n
		}
		i += max(n, 1)
	}
	return open
}

// partialVisual returns the length of a trailing, unfinished directive name.
func partialVisual(s string) int {
	trimmed := strings.TrimRight(s, " \t")
	if strings.HasSuffix(trimmed, visualName) {
		return len(s) - len(trimmed) + len(visualName)
	}
	for n := len(visualName) - 1; n >= 2; n-- {
		if strings.HasSuffix(s, visualName[:n]) {
			return n
		}
	}
	return 0
}

// parseVisual returns the length of the directive opening s, zero if there
// is none. complete is false when more input could still close it. A
// malformed one extends to the first brace on its line, or the line's end.
func parseVisual(s string) (n int, title string, complete bool) {
	if !strings.HasPrefix(s, visualName) {
		return 0, "", false
	}
	i := len(visualName)
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i == len(s) || s[i] != '{' {
		return 0, "", false
	}
	i++
	malformed := func() (int, string, bool) {
		line := strings.TrimRight(lineAt(s, 0), "\r\n")
		if end := strings.IndexByte(line, '}'); end >= 0 {
			return end + 1, title, true
		}
		return len(line), title, len(line) < len(s)
	}
	unfinished := func() (int, string, bool) {
		n, title, _ := malformed()
		return n, title, false
	}
	space := func() {
		for i < len(s) && strings.IndexByte(" \t\r\n,", s[i]) >= 0 {
			i++
		}
	}
	for {
		space()
		if i == len(s) {
			return unfinished()
		}
		if s[i] == '}' {
			return i + 1, title, true
		}
		name := attrNameRe.FindString(s[i:])
		if name == "" {
			return malformed()
		}
		i += len(name)
		space()
		if i == len(s) {
			return unfinished()
		}
		if s[i] != '=' {
			continue // an attribute without a value
		}
		i++
		space()
		if i == len(s) {
			return unfinished()
		}
		var value string
		if quote := s[i]; quote == '"' || quote == '\'' {
			i++
			start := i
			for i < len(s) && s[i] != quote {
				if s[i] == '\n' && i+1 < len(s) && strings.TrimSpace(lineAt(s, i+1)) == "" {
					return malformed() // a quote never spans paragraphs
				}
				if s[i] == '\\' && i+1 < len(s) && s[i+1] == quote {
					i++
				}
				i++
			}
			if i >= len(s) {
				return unfinished()
			}
			value = strings.ReplaceAll(s[start:i], `\`+string(quote), string(quote))
			i++
		} else {
			start := i
			for i < len(s) && strings.IndexByte(" \t\r\n,}", s[i]) < 0 {
				i++
			}
			value = s[start:i]
		}
		if title == "" && strings.EqualFold(name, "title") {
			title = strings.Join(strings.Fields(value), " ")
		}
	}
}

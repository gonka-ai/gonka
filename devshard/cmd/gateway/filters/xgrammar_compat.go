package filters

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// vLLM <= 0.25 on backend=auto admits a constraint xgrammar rejects through the guidance
// fallback, but an engine whose first constrained request picked xgrammar compiles every later
// one with xgrammar, and the compile error kills EngineCore (vllm-project/vllm#43920, fixed by
// vllm-project/vllm#47312). The checks below refuse what xgrammar 0.2.x fails to compile.

// xgrammarRegexProblem names a construct Go's regexp accepts but xgrammar's regex converter
// rejects: NUL, \p/\P outside a class, inline flags and (?P<...>), a leading ']' in a class,
// and \x{..} as a range start or under a quantifier.
func xgrammarRegexProblem(pattern string) string {
	if strings.IndexByte(pattern, 0) >= 0 {
		return "NUL character"
	}
	if hasEmptyAlternative(pattern, false) {
		return "empty alternative"
	}
	inClass := false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '\\':
			if i+1 >= len(pattern) {
				return ""
			}
			next := pattern[i+1]
			switch {
			case !inClass && (next == 'p' || next == 'P'):
				return `Unicode class escape \` + string(next)
			case next == 'Q':
				end := strings.Index(pattern[i+2:], `\E`)
				if end < 0 {
					return ""
				}
				i += 2 + end + 1
				continue
			case next == 'x' && i+2 < len(pattern) && pattern[i+2] == '{':
				if end := strings.IndexByte(pattern[i+3:], '}'); end >= 0 {
					after := i + 3 + end + 1
					if inClass && after+1 < len(pattern) && pattern[after] == '-' && pattern[after+1] != ']' {
						return `\x{...} as a character range start`
					}
					if !inClass && after < len(pattern) && strings.IndexByte("*+{", pattern[after]) >= 0 {
						return `quantified \x{...}`
					}
				}
			}
			i++
		case inClass:
			if c == ']' {
				inClass = false
			}
		case c == '[':
			inClass = true
			if i+1 < len(pattern) && pattern[i+1] == '^' {
				i++
			}
			if i+1 < len(pattern) && pattern[i+1] == ']' {
				return "']' as the first character of a class"
			}
		case c == '(' && strings.HasPrefix(pattern[i:], "(?"):
			if strings.HasPrefix(pattern[i:], "(?:") || strings.HasPrefix(pattern[i:], "(?<") {
				i += 2
				continue
			}
			return "group flags or (?P<name>...)"
		}
	}
	return ""
}

// xgrammarGrammarProblem accepts only an EBNF subset xgrammar compiles (root rule, literals,
// classes, references, groups, * + ? {n,m}, # comments, a trailing (= ...)); a Lark grammar
// is checked after vLLM's own conversion. Repeated rules, empty alternatives and undefined
// references fail.
func xgrammarGrammarProblem(grammar string) string {
	if grammarIsLikelyLark(grammar) {
		converted, err := convertLarkToEBNF(grammar)
		if err != nil {
			return "Lark grammar: " + err.Error()
		}
		if problem := ebnfProblem(converted); problem != "" {
			return "Lark grammar: " + problem
		}
		return ""
	}
	return ebnfProblem(grammar)
}

func ebnfProblem(grammar string) string {
	p := ebnfParser{src: grammar}
	defined := map[string]bool{}
	var referenced []string
	for {
		p.skipSpace()
		if p.eof() {
			break
		}
		name := p.ident()
		if name == "" {
			return fmt.Sprintf("expected a rule name at offset %d", p.pos)
		}
		p.skipSpace()
		if !strings.HasPrefix(p.src[p.pos:], "::=") {
			return fmt.Sprintf("expected ::= after %q", name)
		}
		p.pos += 3
		if defined[name] {
			return fmt.Sprintf("rule %q defined more than once", name)
		}
		defined[name] = true
		refs, problem := p.alternatives(0)
		if problem != "" {
			return fmt.Sprintf("rule %q: %s", name, problem)
		}
		referenced = append(referenced, refs...)
	}
	if !defined["root"] {
		return "no root rule"
	}
	for _, ref := range referenced {
		if !defined[ref] {
			return fmt.Sprintf("rule %q is referenced but not defined", ref)
		}
	}
	return ""
}

type ebnfParser struct {
	src string
	pos int
}

func (p *ebnfParser) eof() bool { return p.pos >= len(p.src) }

func (p *ebnfParser) skipSpace() {
	for !p.eof() {
		switch c := p.src[p.pos]; {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			p.pos++
		case c == '#':
			if end := strings.IndexByte(p.src[p.pos:], '\n'); end >= 0 {
				p.pos += end
			} else {
				p.pos = len(p.src)
			}
		default:
			return
		}
	}
}

// skipBlanks skips whitespace but not comments: xgrammar lets a quantifier follow a line break.
func (p *ebnfParser) skipBlanks() {
	for !p.eof() && strings.IndexByte(" \t\r\n", p.src[p.pos]) >= 0 {
		p.pos++
	}
}

func isIdentByte(c byte, first bool) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		(!first && (c == '-' || (c >= '0' && c <= '9')))
}

func (p *ebnfParser) ident() string {
	start := p.pos
	for !p.eof() && isIdentByte(p.src[p.pos], p.pos == start) {
		p.pos++
	}
	return p.src[start:p.pos]
}

// atRuleStart reports whether the next tokens are `name ::=`, the start of the next rule.
func (p *ebnfParser) atRuleStart() bool {
	save := p.pos
	defer func() { p.pos = save }()
	if p.ident() == "" {
		return false
	}
	p.skipSpace()
	return strings.HasPrefix(p.src[p.pos:], "::=")
}

// alternatives parses `seq | seq ...` up to the next rule (depth 0) or `)` (depth > 0).
func (p *ebnfParser) alternatives(depth int) ([]string, string) {
	var refs []string
	for {
		items := 0
		for {
			p.skipSpace()
			if p.eof() || p.src[p.pos] == '|' || p.src[p.pos] == ')' || (depth == 0 && p.atRuleStart()) {
				break
			}
			if strings.HasPrefix(p.src[p.pos:], "(=") {
				if depth > 0 || items == 0 {
					return nil, "lookahead is only supported at the end of a rule"
				}
				lookRefs, problem := p.lookahead()
				return append(refs, lookRefs...), problem
			}
			itemRefs, problem := p.item(depth)
			if problem != "" {
				return nil, problem
			}
			refs = append(refs, itemRefs...)
			if problem := p.quantifier(); problem != "" {
				return nil, problem
			}
			items++
		}
		if items == 0 {
			return nil, "empty alternative"
		}
		if p.eof() || p.src[p.pos] != '|' {
			return refs, ""
		}
		p.pos++
	}
}

// lookahead reads a trailing `(= seq)`, which must end the rule.
func (p *ebnfParser) lookahead() ([]string, string) {
	p.pos += 2
	var refs []string
	for items := 0; ; items++ {
		p.skipSpace()
		if p.eof() || p.src[p.pos] == '|' {
			return nil, "unsupported lookahead"
		}
		if p.src[p.pos] == ')' {
			if items == 0 {
				return nil, "empty lookahead"
			}
			p.pos++
			break
		}
		itemRefs, problem := p.item(1)
		if problem != "" {
			return nil, problem
		}
		refs = append(refs, itemRefs...)
		if problem := p.quantifier(); problem != "" {
			return nil, problem
		}
	}
	p.skipSpace()
	if !p.eof() && !p.atRuleStart() {
		return nil, "lookahead is only supported at the end of a rule"
	}
	return refs, ""
}

func (p *ebnfParser) item(depth int) ([]string, string) {
	switch c := p.src[p.pos]; {
	case c == '"':
		return nil, p.literal()
	case c == '[':
		return nil, p.class()
	case c == '(':
		p.pos++
		refs, problem := p.alternatives(depth + 1)
		if problem != "" {
			return nil, problem
		}
		if p.eof() || p.src[p.pos] != ')' {
			return nil, "unclosed group"
		}
		p.pos++
		return refs, ""
	case isIdentByte(c, true):
		return []string{p.ident()}, ""
	default:
		return nil, fmt.Sprintf("unsupported token %q at offset %d", c, p.pos)
	}
}

func (p *ebnfParser) quantifier() string {
	p.skipBlanks()
	if p.eof() {
		return ""
	}
	switch p.src[p.pos] {
	case '*', '+', '?':
		p.pos++
	case '{':
		end := strings.IndexByte(p.src[p.pos:], '}')
		if end < 0 {
			return "unclosed repetition"
		}
		body := p.src[p.pos+1 : p.pos+end]
		lo, hi, hasComma := strings.Cut(body, ",")
		lo, hi = strings.TrimSpace(lo), strings.TrimSpace(hi)
		if !allDigits(lo) || (hasComma && hi != "" && !allDigits(hi)) {
			return fmt.Sprintf("unsupported repetition {%s}", body)
		}
		if hasComma && hi != "" && atoiSmall(hi) < atoiSmall(lo) {
			return fmt.Sprintf("repetition {%s} has max below min", body)
		}
		p.pos += end + 1
	default:
		return ""
	}
	p.skipBlanks()
	if !p.eof() && strings.IndexByte("*+?{", p.src[p.pos]) >= 0 {
		return "two consecutive repetition operators"
	}
	return ""
}

// literal reads "..." with the escapes xgrammar decodes.
func (p *ebnfParser) literal() string {
	p.pos++
	for !p.eof() {
		switch c := p.src[p.pos]; c {
		case '"':
			p.pos++
			return ""
		case '\n', 0:
			return "unsupported character in literal"
		case '\\':
			if _, problem := p.escape(""); problem != "" {
				return problem
			}
		default:
			p.pos++
		}
	}
	return "unclosed literal"
}

// class reads [...]: ranges must be ordered, escapes as in literals plus more punctuation.
func (p *ebnfParser) class() string {
	p.pos++
	if strings.HasPrefix(p.src[p.pos:], "]") || strings.HasPrefix(p.src[p.pos:], "^]") {
		p.pos += strings.IndexByte(p.src[p.pos:], ']') + 1
		return ""
	}
	if !p.eof() && p.src[p.pos] == '^' {
		p.pos++
	}
	members := 0
	for !p.eof() {
		if p.src[p.pos] == ']' && members > 0 {
			p.pos++
			return ""
		}
		lo, problem := p.classChar()
		if problem != "" {
			return problem
		}
		members++
		if p.pos+1 < len(p.src) && p.src[p.pos] == '-' && p.src[p.pos+1] != ']' {
			p.pos++
			hi, problem := p.classChar()
			if problem != "" {
				return problem
			}
			if hi < lo {
				return "character range out of order"
			}
		}
	}
	return "unclosed character class"
}

func (p *ebnfParser) classChar() (rune, string) {
	c := p.src[p.pos]
	switch {
	case c == '\n' || c == 0 || c == ']':
		return 0, "unsupported character in character class"
	case c == '\\':
		return p.escape(`$()*+-.[]^{|}`)
	case c < 0x80:
		p.pos++
		return rune(c), ""
	default:
		r := []rune(p.src[p.pos:min(len(p.src), p.pos+4)])[0]
		p.pos += len(string(r))
		return r, ""
	}
}

// escape reads the escapes xgrammar 0.2.7 decodes: \0 \a \b \e \f \n \r \t \v, the
// punctuation \\ \" \' \/ \? plus the extra punctuation a class allows, and \xHH \uHHHH \UHHHHHHHH.
func (p *ebnfParser) escape(extraPunct string) (rune, string) {
	if p.pos+1 >= len(p.src) {
		return 0, "dangling escape"
	}
	c := p.src[p.pos+1]
	controls := map[byte]rune{'0': 0, 'a': 7, 'b': 8, 'e': 27, 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}
	if r, ok := controls[c]; ok {
		p.pos += 2
		return r, ""
	}
	if strings.IndexByte(`\"'/?`, c) >= 0 || strings.IndexByte(extraPunct, c) >= 0 {
		p.pos += 2
		return rune(c), ""
	}
	width := map[byte]int{'x': 2, 'u': 4, 'U': 8}[c]
	if width == 0 {
		return 0, fmt.Sprintf(`unsupported escape \%c`, c)
	}
	var r rune
	digits := 0
	for ; digits < width && p.pos+2+digits < len(p.src); digits++ {
		v := strings.IndexByte("0123456789abcdefABCDEF", p.src[p.pos+2+digits])
		if v < 0 {
			break
		}
		if v >= 16 {
			v -= 6
		}
		r = r<<4 | rune(v)
	}
	// xgrammar reads \x with one or two hex digits, \u and \U only with all four or eight.
	if digits == 0 || (c != 'x' && digits < width) {
		return 0, fmt.Sprintf(`malformed escape \%c`, c)
	}
	if r > 0x10FFFF {
		return 0, fmt.Sprintf(`escape \%c out of range`, c)
	}
	p.pos += 2 + digits
	return r, ""
}

func allDigits(s string) bool {
	if s == "" || len(s) > 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func atoiSmall(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

var (
	larkComment    = regexp.MustCompile(`(#|//).*$`)
	larkQuoted     = regexp.MustCompile(`'([^']*)'`)
	larkDoubleQ    = regexp.MustCompile(`"[^"]*"`)
	larkOperators  = regexp.MustCompile(`[+*?()|\[\]{}]`)
	larkIdentifier = regexp.MustCompile(`\b[a-zA-Z_][a-zA-Z0-9_]*\b`)
)

// pyStrip trims what Python's str.strip() trims, which includes \x1c-\x1f.
func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}

func larkCleanLine(line string) string { return pyStrip(larkComment.ReplaceAllString(line, "")) }

// grammarIsLikelyLark mirrors vLLM's grammar_is_likely_lark.
func grammarIsLikelyLark(grammar string) bool {
	for _, line := range strings.Split(grammar, "\n") {
		if strings.Contains(larkCleanLine(line), "::=") {
			return false
		}
	}
	return grammar != ""
}

// convertLarkToEBNF mirrors vLLM's convert_lark_to_ebnf (vllm/v1/structured_output/utils.py,
// v0.20-v0.25), including the inputs it rejects.
func convertLarkToEBNF(grammar string) (string, error) {
	if pyStrip(grammar) == "" {
		return "", fmt.Errorf("empty grammar")
	}
	lines := strings.Split(grammar, "\n")
	for i := range lines {
		lines[i] = larkCleanLine(lines[i])
	}
	ruleName := func(s string) string { return strings.Trim(pyStrip(s), "?") }
	defined := map[string]bool{}
	firstRule := ""
	for _, line := range lines {
		if line == "" || strings.HasPrefix(line, "|") || !strings.Contains(line, ":") {
			continue
		}
		name := ruleName(strings.SplitN(line, ":", 2)[0])
		defined[name] = true
		if firstRule == "" || name == "start" {
			firstRule = name
		}
	}
	if len(defined) == 0 {
		return "", fmt.Errorf("no valid rules found")
	}
	out := []string{"root ::= " + firstRule}
	referenced := map[string]bool{}
	current, definition := "", []string(nil)
	addDefinition := func(text string) error {
		if strings.Count(text, "'")%2 != 0 || strings.Count(text, `"`)%2 != 0 {
			return fmt.Errorf("mismatched quotes in rule %q", current)
		}
		text = larkQuoted.ReplaceAllString(text, `"$1"`)
		refsText := larkOperators.ReplaceAllString(larkDoubleQ.ReplaceAllString(text, ""), " ")
		for _, ref := range larkIdentifier.FindAllString(refsText, -1) {
			referenced[ref] = true
		}
		definition = append(definition, pyStrip(text))
		return nil
	}
	for _, line := range lines {
		switch {
		case line == "":
		case strings.Contains(line, ":") && !strings.HasPrefix(line, "|"):
			if current != "" {
				out = append(out, current+" ::= "+strings.Join(definition, " | "))
			}
			name, text, _ := strings.Cut(line, ":")
			current, definition = ruleName(name), nil
			if err := addDefinition(text); err != nil {
				return "", err
			}
		case strings.HasPrefix(line, "|"):
			if current == "" {
				return "", fmt.Errorf("alternative without a rule")
			}
			if err := addDefinition(line[1:]); err != nil {
				return "", err
			}
		}
	}
	if current != "" {
		out = append(out, current+" ::= "+strings.Join(definition, " | "))
	}
	for ref := range referenced {
		if !defined[ref] && ref != "root" {
			return "", fmt.Errorf("rule %q is referenced but not defined", ref)
		}
	}
	return strings.Join(out, "\n"), nil
}

// hasEmptyAlternative reports the | branches xgrammar 0.1.x (mlnode 3.0.14) fails on: inside a
// group an empty first/middle or anchor-only branch; at the top an empty or anchor-only middle one, or any in a whole regex.
func hasEmptyAlternative(pattern string, wholeRegex bool) bool {
	type level struct{ content, anchor, alternated bool }
	stack := []level{{}}
	inClass := false
	for i := 0; i < len(pattern); i++ {
		top := &stack[len(stack)-1]
		strict := wholeRegex || len(stack) > 1
		c := pattern[i]
		switch {
		case c == '\\':
			if strings.HasPrefix(pattern[i:], `\Q`) {
				if end := strings.Index(pattern[i+2:], `\E`); end >= 0 {
					i += 2 + end + 1
				} else {
					i = len(pattern)
				}
			} else {
				i++
			}
			top.content = true
		case inClass:
			if c == ']' {
				inClass = false
			}
		case c == '[':
			inClass = true
			top.content = true
			if strings.HasPrefix(pattern[i:], "[^]") || strings.HasPrefix(pattern[i:], "[]") {
				i += strings.IndexByte(pattern[i:], ']')
			}
		case c == '(':
			top.content = true
			if strings.HasPrefix(pattern[i:], "(?") {
				if end := strings.IndexAny(pattern[i+2:], ":>"); end >= 0 {
					i += 2 + end
				}
			}
			stack = append(stack, level{})
		case c == ')':
			if top.alternated && !top.content && top.anchor {
				return true
			}
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case c == '|':
			if !top.content && (strict || top.alternated) {
				return true
			}
			*top = level{alternated: true}
		case c == '^' || c == '$':
			top.anchor = true
		default:
			top.content = true
		}
	}
	top := stack[len(stack)-1]
	return wholeRegex && top.alternated && !top.content
}

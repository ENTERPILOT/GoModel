package stringreplace

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/enterpilot/gomodel/pluginapi"
)

// separator splits a rule line into its find and replace sides.
const separator = " => "

// rule is one compiled "find => replace" line.
type rule struct {
	find    string // as written, for summaries
	re      *regexp.Regexp
	replace string
	literal bool
	// byNum and byName are what the replacement copies: a group by
	// number, a name. Only a copied group must lie on character
	// boundaries when a match is copied as it is — see copies.
	byNum  map[int]bool
	byName map[string]bool
}

// referenced returns what a replacement template copies, read exactly as
// regexp.Expand reads it: $name, ${name} and $$ for a literal $. A name
// is the longest run of letters, digits and underscores; a braced one
// must end at the closing brace, or the "$" is literal text and the
// template goes on right after it.
func referenced(re *regexp.Regexp, tpl string) (*rule, error) {
	names := re.SubexpNames()
	r := &rule{byNum: map[int]bool{}, byName: map[string]bool{}}
	for i := 0; i < len(tpl); i++ {
		if tpl[i] != '$' {
			continue
		}
		if i+1 < len(tpl) && tpl[i+1] == '$' {
			i++
			continue
		}
		name, rest, ok := extractName(tpl[i+1:])
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(name); err == nil {
			if n < len(names) {
				r.byNum[n] = true
			}
		} else {
			r.byName[name] = true
		}
		i = len(tpl) - len(rest) - 1
	}
	return r, nil
}

// extractName mirrors regexp's own extract: a leading name or {name}.
func extractName(s string) (name, rest string, ok bool) {
	if s == "" {
		return
	}
	brace := false
	if s[0] == '{' {
		brace, s = true, s[1:]
	}
	i := 0
	for i < len(s) {
		c, size := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsLetter(c) && !unicode.IsDigit(c) && c != '_' {
			break
		}
		i += size
	}
	if i == 0 {
		return
	}
	name = s[:i]
	if brace {
		if i >= len(s) || s[i] != '}' {
			return "", "", false // missing closing brace
		}
		i++
	}
	return name, s[i:], true
}

// copies reports whether the replacement copies group g of a match, the
// way Expand resolves it: by number, or by name — the first group of
// that name that took part in the match.
func (r *rule) copies(g int, m []int, names []string) bool {
	if r.byNum[g] {
		return true
	}
	if g >= len(names) || names[g] == "" || !r.byName[names[g]] {
		return false
	}
	for i, n := range names {
		if n == names[g] && 2*i+1 < len(m) && m[2*i] >= 0 {
			return i == g
		}
	}
	return false
}

// parseRules compiles the rule lines. Blank lines and lines starting with #
// are ignored. In literal mode both sides understand the escapes \n, \t,
// and \\. In regex mode the find side is passed to RE2 as written (it has
// its own escapes) and only the replace side is unescaped; $1 refers to a
// capture group.
func parseRules(entries []string, mode string, caseInsensitive bool) ([]rule, error) {
	var rules []rule
	for i, line := range entries {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		r, err := parseRule(line, mode, caseInsensitive)
		if err != nil {
			return nil, fmt.Errorf("string_replace: rules line %d: %w", i+1, err)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

func parseRule(line, mode string, caseInsensitive bool) (rule, error) {
	find, replace, ok := strings.Cut(line, separator)
	if !ok {
		// Allow a trailing separator with an empty replacement even when
		// the editor trimmed the trailing space.
		if before, ok0 := strings.CutSuffix(line, strings.TrimRight(separator, " ")); ok0 {
			find, ok = before, true
		}
		if !ok {
			return rule{}, fmt.Errorf("expected \"find => replace\", got %q", strings.TrimSpace(line))
		}
	}
	find = strings.TrimRight(find, " ")
	find = strings.TrimLeft(find, " ")
	if find == "" {
		return rule{}, fmt.Errorf("find side is empty in %q", strings.TrimSpace(line))
	}
	replace = unescape(strings.TrimRight(replace, "\r"))
	r := rule{find: find, replace: replace, literal: mode == ModeLiteral}
	pattern := find
	if r.literal {
		pattern = regexp.QuoteMeta(unescape(find))
	}
	if caseInsensitive {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return rule{}, fmt.Errorf("invalid regex %q: %w", find, err)
	}
	if re.MatchString("") {
		return rule{}, fmt.Errorf("pattern %q matches the empty string", find)
	}
	r.re = re
	ref, err := referenced(re, r.replace)
	if err != nil {
		return rule{}, err
	}
	r.byNum, r.byName = ref.byNum, ref.byName
	return r, nil
}

// unescape expands \n, \t, and \; any other backslash sequence is kept.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case '\\':
			b.WriteByte('\\')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i+1])
		}
		i++
	}
	return b.String()
}

// span says which matches of a text are due. Text in the prompt and
// response phases is whole: every match is due. A streamed window starts
// with skip bytes an earlier window already transformed (see
// pluginapi.StreamEvent.Overlap), and unless it is final its end can still
// grow: a match that touches the end and fits in hold runes is left for the
// next window, which shows it again, so an open-ended pattern such as
// `sk-[A-Za-z0-9]{20,}` is rewritten whole instead of leaking the rest of a
// key. A match ending exactly at skip is such a held match and is due now.
type span struct {
	skip  int
	hold  int
	final bool
}

// whole is the span of a text that is not streamed.
var whole = span{final: true}

// due reports whether match m (submatch indexes into s) is rewritten now.
func (w span) due(s string, m []int) bool {
	fits := utf8.RuneCountInString(s[m[0]:m[1]]) <= w.hold
	switch {
	case m[1] < w.skip:
		return false // an earlier window already transformed it
	case m[1] == w.skip:
		return w.skip > 0 && fits // held at the end of the previous window
	}
	return w.final || m[1] < len(s) || m[0] == m[1] || !fits
}

// apply runs every rule in order over s and returns the result with the
// total number of replacements, rewriting only the matches w says are due.
func apply(rules []rule, s string, w span) (string, int) {
	return applyWhere(rules, s, w, nil, nil)
}

// applyWhere is apply for the matches where ok holds (every match when ok
// is nil), each replacement passed through enc (as written when nil).
func applyWhere(rules []rule, s string, w span, ok func(*rule, string, []int) bool, enc func(string) string) (string, int) {
	total := 0
	for _, r := range rules {
		out, n, first := r.replaceDue(s, w, ok, enc)
		if n == 0 {
			continue
		}
		total += n
		s = out
		// Everything from the first edit on is fresh output; the next rule
		// may match it.
		w.skip = min(w.skip, first)
	}
	return s, total
}

// replaceDue applies r to every due match (and to the matches where ok
// holds, when ok is set), each replacement through enc, and returns the
// result, the number of replacements, and the start of the first one.
func (r rule) replaceDue(s string, w span, ok func(*rule, string, []int) bool, enc func(string) string) (string, int, int) {
	var b strings.Builder
	last, n, first := 0, 0, -1
	for _, m := range r.re.FindAllStringSubmatchIndex(s, -1) {
		if !w.due(s, m) || (ok != nil && !ok(&r, s, m)) {
			continue
		}
		if first < 0 {
			first = m[0]
		}
		b.WriteString(s[last:m[0]])
		// Only the rule's own text goes through enc: a capture copies text
		// that is encoded already, and encoding it again would double it.
		tpl := r.replace
		if enc != nil {
			tpl = enc(tpl)
		}
		var rep string
		if r.literal {
			rep = tpl
		} else {
			rep = string(r.re.ExpandString(nil, tpl, s, m))
		}
		b.WriteString(rep)
		last = m[1]
		n++
	}
	if n == 0 {
		return s, 0, -1
	}
	b.WriteString(s[last:])
	return b.String(), n, first
}

// count returns how many matches of s are due without editing it (the
// matches where ok holds, when ok is set).
func count(rules []rule, s string, w span) int {
	return countWhere(rules, s, w, nil)
}

func countWhere(rules []rule, s string, w span, ok func(*rule, string, []int) bool) int {
	total := 0
	for _, r := range rules {
		for _, m := range r.re.FindAllStringIndex(s, -1) {
			if w.due(s, m) && (ok == nil || ok(&r, s, m)) {
				total++
			}
		}
	}
	return total
}

// overlapBytes converts the event's Overlap (runes) to a byte offset in
// its text.
func overlapBytes(ev *pluginapi.StreamEvent) int {
	if ev == nil || ev.Overlap <= 0 {
		return 0
	}
	offset := 0
	for i := 0; i < ev.Overlap && offset < len(ev.Text); i++ {
		_, size := utf8.DecodeRuneInString(ev.Text[offset:])
		offset += size
	}
	return offset
}

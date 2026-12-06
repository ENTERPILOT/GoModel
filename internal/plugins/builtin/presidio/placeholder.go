package presidio

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// DefaultPlaceholderFormat is how replace writes a placeholder unless
// placeholder_format says otherwise: "<PERSON_1>".
const DefaultPlaceholderFormat = "<{entity}_{n}>"

const (
	entityToken = "{entity}"
	numberToken = "{n}"
	// idToken is the keyed-hash alternative to {n}: see placeholderID.
	idToken = "{id}"
	// idLength is the length of a hashed ID in base32 characters: 60 bits,
	// so two distinct values colliding needs about 1.26 billion of them for
	// an even chance.
	idLength = 12
	// idClass matches one character of a hashed ID: base32, lower case in
	// the placeholder; the patterns are case-insensitive like the rest.
	idClass = "[a-z2-7]"
)

// placeholderFormat renders placeholders, numbered ("<PERSON_1>") or hashed
// ("<PERSON_x7k2p5q4m3ab>"), and finds them again in the spellings models
// and renderers turn them into: any letter case, Markdown-escaped
// ("\<PERSON\_1\>"), HTML-escaped ("&lt;PERSON_1&gt;"), and, in raw JSON,
// with \u-escaped punctuation ("<PERSON_1>").
type placeholderFormat struct {
	format string
	// hashed selects {id} over {n}.
	hashed bool
	// text finds placeholders in plain text, json in raw JSON text
	// (streamed tool-call arguments), and any in either, for reserving.
	// The groups capture the entity type and the number, in the order
	// the format names them (numberFirst).
	text, json, any *regexp.Regexp
	numberFirst     bool
	// hints holds bytes one of which every match contains.
	hints string
	// edges holds the punctuation that bounds the entity type, which the
	// type itself cannot contain (see entityClass).
	edges string
	// open and close are what the format writes before the entity and
	// after the number: "<" and ">" for "<{entity}_{n}>"; openings and
	// closings are the spellings text may carry instead: a Markdown
	// backslash before it, an HTML entity.
	open, close        string
	openings, closings []string
}

// spellings lists how a literal of the format appears in plain text: as
// itself, after a Markdown backslash, and as its HTML entity.
func spellings(c string) []string {
	if c == "" {
		return nil
	}
	out := []string{c, `\` + c}
	if entity, ok := htmlEntities[c[0]]; ok && len(c) == 1 {
		out = append(out, entity)
	}
	return out
}

// lastSpelling returns the byte position of the latest of spellings in s,
// or -1 — compared without regard to case, as the pattern matches one.
func lastSpelling(s string, spellings []string) int {
	at := -1
	for _, sp := range spellings {
		for i := len(s) - len(sp); i > at; i-- {
			if i >= 0 && strings.EqualFold(s[i:i+len(sp)], sp) {
				at = i
				break
			}
		}
	}
	return at
}

// hasSpelling reports whether s contains any of spellings, without
// regard to case.
func hasSpelling(s string, spellings []string) bool {
	for _, sp := range spellings {
		for i := 0; i+len(sp) <= len(s); i++ {
			if strings.EqualFold(s[i:i+len(sp)], sp) {
				return true
			}
		}
	}
	return false
}

type patternMode int

const (
	modeText patternMode = iota
	modeJSON
	modeAny
)

// htmlEntities are the escapes HTML sanitizers write for the punctuation a
// placeholder format may use.
var htmlEntities = map[byte]string{'<': "&lt;", '>': "&gt;", '&': "&amp;"}

// parsePlaceholderFormat validates format: one {entity} and one {n} or
// {id} with something between them, the rest printable ASCII other than
// \, ", { and }, starting and ending with a punctuation character so a
// placeholder has clear edges.
func parsePlaceholderFormat(format string) (*placeholderFormat, error) {
	n, id := strings.Count(format, numberToken), strings.Count(format, idToken)
	switch {
	case n == 1 && id == 1:
		return nil, fmt.Errorf("must use %s or %s, not both", numberToken, idToken)
	case n+id != 1 && id > 0:
		return nil, fmt.Errorf("must contain %s and %s once each", entityToken, idToken)
	case n+id != 1 || strings.Count(format, entityToken) != 1:
		tok := numberToken
		if id > 0 {
			tok = idToken
		}
		return nil, fmt.Errorf("must contain %s and %s once each", entityToken, tok)
	}
	// Adjacent, PERSON1 number 1 and PERSON number 11 would look the same.
	for _, tok := range []string{numberToken, idToken} {
		if strings.Contains(format, entityToken+tok) || strings.Contains(format, tok+entityToken) {
			return nil, fmt.Errorf("must separate %s and %s, such as %s", entityToken, tok, DefaultPlaceholderFormat)
		}
	}
	literal := strings.NewReplacer(entityToken, "", numberToken, "", idToken, "").Replace(format)
	for i := 0; i < len(literal); i++ {
		c := literal[i]
		if c < 0x20 || c > 0x7e || strings.IndexByte(`\"{}`, c) >= 0 {
			return nil, fmt.Errorf("may only add printable ASCII other than \\, \", { and }")
		}
	}
	// A format starting or ending with a token has a brace there.
	first, last := format[0], format[len(format)-1]
	if !punct(first) || !punct(last) || first == '{' || last == '}' {
		return nil, fmt.Errorf("must start and end with a punctuation character, such as <...> or [...]")
	}
	f := &placeholderFormat{format: format, hashed: id == 1, hints: string(format[0]) + `\\&`}
	f.numberFirst = strings.Index(format, f.numberTok()) < strings.Index(format, entityToken)
	f.edges = f.entityEdges()
	// What precedes the first token and follows the last one — not the
	// text before the entity, which for a number-first format still
	// holds the number token and never appears rendered.
	if i := strings.IndexByte(format, '{'); i >= 0 {
		f.open = format[:i]
	}
	if i := strings.LastIndexAny(format, "}"); i >= 0 && i+1 <= len(format) {
		f.close = format[i+1:]
	}
	f.openings = spellings(f.open)
	f.closings = spellings(f.close)
	f.text = regexp.MustCompile(f.pattern(modeText))
	f.json = regexp.MustCompile(f.pattern(modeJSON))
	f.any = regexp.MustCompile(f.pattern(modeAny))
	return f, nil
}

// numberTok is the token that names the ID: {n}, or {id} in a hashed format.
func (f *placeholderFormat) numberTok() string {
	if f.hashed {
		return idToken
	}
	return numberToken
}

// punct reports whether c is ASCII punctuation (the underscore included),
// which Markdown may escape with a backslash.
func punct(c byte) bool {
	alnum := '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
	return c > 0x20 && c < 0x7f && !alnum
}

// pattern compiles the format into a case-insensitive expression for mode.
func (f *placeholderFormat) pattern(mode patternMode) string {
	var b strings.Builder
	b.WriteString("(?i)")
	for rest := f.format; rest != ""; {
		switch {
		case strings.HasPrefix(rest, entityToken):
			// Underscores inside the type may be Markdown-escaped too.
			fmt.Fprintf(&b, "((?:%s|%s)+)", f.entityClass(), literalPattern('_', mode))
			rest = rest[len(entityToken):]
		case strings.HasPrefix(rest, numberToken):
			b.WriteString("([0-9]+)")
			rest = rest[len(numberToken):]
		case strings.HasPrefix(rest, idToken):
			fmt.Fprintf(&b, "(%s{%d})", idClass, idLength)
			rest = rest[len(idToken):]
		default:
			b.WriteString(literalPattern(rest[0], mode))
			rest = rest[1:]
		}
	}
	return b.String()
}

// entityClass matches one character of an entity type. Ad hoc recognizers
// may name types with any characters, so it takes everything but
// whitespace, the characters escapes start with, and the punctuation that
// can mark where the type starts or ends: the format's prefix and what
// follows {entity}. Punctuation only between {n} and {entity}, such as the
// "." of "[{n}.{entity}]", may occur in the type: the number bounds it.
func (f *placeholderFormat) entityClass() string {
	var b strings.Builder
	b.WriteString(`[^\s\\"&;`)
	for i := 0; i < len(f.edges); i++ {
		// Escaped, so "-" cannot form a range.
		b.WriteByte('\\')
		b.WriteByte(f.edges[i])
	}
	b.WriteString("]")
	return b.String()
}

// entityEdges returns the punctuation entityClass leaves out.
func (f *placeholderFormat) entityEdges() string {
	entity, number := strings.Index(f.format, entityToken), strings.Index(f.format, f.numberTok())
	edges := f.format[:min(entity, number)] + f.format[entity+len(entityToken):]
	edges = strings.Replace(edges, f.numberTok(), "", 1)
	var out []byte
	for i := 0; i < len(edges); i++ {
		if punct(edges[i]) {
			out = append(out, edges[i])
		}
	}
	return string(out)
}

// literalPattern matches one literal character of the format and the
// escaped spellings of it that mode allows.
func literalPattern(c byte, mode patternMode) string {
	quoted := regexp.QuoteMeta(string(c))
	if !punct(c) {
		return quoted
	}
	alts := []string{}
	switch mode {
	case modeText:
		alts = append(alts, `\\?`+quoted)
	case modeJSON:
		// A Markdown backslash is itself escaped in JSON.
		alts = append(alts, `(?:\\\\)?`+quoted, fmt.Sprintf(`\\u%04x`, c))
	case modeAny:
		alts = append(alts, `\\?`+quoted, fmt.Sprintf(`\\u%04x`, c))
	}
	if entity, ok := htmlEntities[c]; ok {
		alts = append(alts, regexp.QuoteMeta(entity))
	}
	if len(alts) == 1 {
		return alts[0]
	}
	return "(?:" + strings.Join(alts, "|") + ")"
}

// render writes the placeholder for the ID n of entity, a number or a
// hashed ID. A character the patterns cannot find in a type (whitespace,
// \, ", &, ; and the edge punctuation, such as the "-" of "ZIP-CODE" in
// "<{entity}-{n}>") is written as an underscore, which a type may always
// hold.
func (f *placeholderFormat) render(entity string, n string) string {
	entity = strings.Map(func(r rune) rune {
		if r != '_' && strings.ContainsRune(" \t\n\f\r\\\"&;"+f.edges, r) {
			return '_'
		}
		return r
	}, entity)
	return strings.NewReplacer(entityToken, entity, numberToken, n, idToken, n).Replace(f.format)
}

// key is the lookup key of a placeholder: its canonical spelling,
// upper-cased, so every variant of it finds the same entry.
func (f *placeholderFormat) key(placeholder string) string {
	return strings.ToUpper(placeholder)
}

// unescapeEntity undoes the escapes an entity type may carry in a match:
// "\u005f" for an underscore in JSON, and Markdown backslashes.
var unescapeEntity = strings.NewReplacer(`\u005f`, "_", `\u005F`, "_", `\U005f`, "_", `\U005F`, "_", `\`, "")

// matchKey is the lookup key of a match of one of the format's patterns.
func (f *placeholderFormat) matchKey(text string, loc []int) string {
	entity, number := text[loc[2]:loc[3]], text[loc[4]:loc[5]]
	if f.numberFirst {
		number, entity = entity, number
	}
	return strings.ToUpper(strings.NewReplacer(entityToken, unescapeEntity.Replace(entity), f.numberTok(), number).Replace(f.format))
}

// mayContain reports whether text may hold a placeholder, cheaply.
func (f *placeholderFormat) mayContain(text string) bool {
	return strings.ContainsAny(text, f.hints)
}

// rx is the placeholder pattern for text, or for raw JSON text where the
// punctuation may be \u-escaped.
func (f *placeholderFormat) rx(raw bool) *regexp.Regexp {
	if raw {
		return f.json
	}
	return f.text
}

// escapedLiteral reports whether a match in raw JSON starts with a
// backslash that is itself escaped: that is literal text, not a placeholder
// the restore, a count or a replacement may touch.
func escapedLiteral(text string, loc []int) bool {
	return text[loc[0]] == '\\' && escapedAt(text, loc[0])
}

// countIn counts the placeholders the restore would find in text, in the
// spellings its pattern matches; in raw JSON an escaped literal does not
// count.
func (f *placeholderFormat) countIn(text string, raw bool) int {
	if !f.mayContain(text) {
		return 0
	}
	n := 0
	for _, loc := range f.rx(raw).FindAllStringSubmatchIndex(text, -1) {
		if raw && escapedLiteral(text, loc) {
			continue
		}
		n++
	}
	return n
}

// replaceAll swaps every placeholder in text for replacement, in the
// spellings the restore would find. raw writes the replacement JSON-escaped
// and leaves an escaped literal alone.
func (f *placeholderFormat) replaceAll(text, replacement string, raw bool) string {
	if !f.mayContain(text) {
		return text
	}
	matches := f.rx(raw).FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	if raw {
		encoded, err := json.Marshal(replacement)
		if err != nil {
			return text
		}
		replacement = string(encoded[1 : len(encoded)-1])
	}
	var b strings.Builder
	last := 0
	for _, loc := range matches {
		if raw && escapedLiteral(text, loc) {
			continue
		}
		b.WriteString(text[last:loc[0]])
		b.WriteString(replacement)
		last = loc[1]
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

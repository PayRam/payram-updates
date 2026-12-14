package dbexec

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// restoreGuard sits between a backup's SQL and the psql that runs it when
// that psql is the postgres superuser (a peer login). The restore transaction
// drops to the database's own user with SET LOCAL ROLE, but a superuser's
// session can undo that with one statement (RESET ROLE, SET ROLE postgres,
// set_config('role', ...) even inside a column default, a function or trigger
// that does either, a COMMIT that ends the transaction and with it the role,
// a psql \! that runs a program as the postgres OS user). A backup file is
// data, and one handed over for support is not trusted, so only the
// statements pg_dump writes for the tables, sequences, indexes and
// constraints PayRam's schema is made of pass. Anything else stops the
// restore before it reaches psql, with the transaction still open: it rolls
// back and nothing is committed.
//
// Allowed, as pg_dump and pg_restore write them:
//
//	SET <parameter> ...                 (not ROLE or SESSION AUTHORIZATION)
//	SELECT pg_catalog.set_config('search_path', ...)   (alone, once)
//	SELECT pg_catalog.setval(...)                      (alone)
//	CREATE [UNIQUE | UNLOGGED] TABLE | SEQUENCE | INDEX ...
//	ALTER TABLE | SEQUENCE | INDEX ...
//	COMMENT ON ...
//	COPY ... FROM stdin   and its data up to the line \.
//	\restrict <key> and \unrestrict <key>  (pg_dump's own guard on meta-commands)
//
//	CREATE FUNCTION | TRIGGER ...       (only payramSchemaStatements, whole)
//
// set_config appears nowhere else (a column default or a check expression
// could call it). PayRam's schema has one function and one trigger (since
// v3.14), so a function or trigger passes only when the whole statement, as
// pg_dump writes it, is one of payramSchemaStatements: the body included, so
// a backup whose function body was changed is refused. A backup that needs
// anything else (other functions or triggers, extensions, views, types, DO
// blocks) is refused with an instruction to restore it by hand.
type restoreGuard struct {
	out io.Writer
	err error

	partial []byte       // an incomplete line
	stmt    bytes.Buffer // the statement being read, not yet forwarded
	tokens  []string     // its top-level tokens
	lexer   lexState
	depth   int    // parenthesis depth
	dollar  string // the open dollar-quote tag
	comment int    // block comment depth
	inCopy  bool   // lines are COPY data until \.
	escape  bool   // inside an E'...' string
	inWord  bool   // the last character was part of a word
	lineNo  int

	// norm is the statement as compared with payramSchemaStatements:
	// comments dropped, whitespace outside quotes collapsed to one space,
	// quoted text and dollar-quoted bodies kept byte for byte.
	norm      strings.Builder
	normSpace bool // whitespace or a comment was seen since the last text
}

// payramSchemaStatements are the only functions and triggers a restore
// accepts, exactly as pg_dump writes them (normalized as in restoreGuard.norm).
// They come from payram-core's migration 202612101200 (v3.14): the trigger
// that keeps Smart Bridge quote notes append-only. A new function or trigger
// in core's schema needs a line here, or backups of that release are refused.
var payramSchemaStatements = map[string]bool{
	"CREATE FUNCTION public.bridge_quote_notes_refuse_change() RETURNS trigger LANGUAGE plpgsql AS $$\n" +
		"BEGIN\n\tRAISE EXCEPTION 'bridge_quote_notes is append-only: a note is never changed or removed';\nEND;\n$$": true,
	"CREATE TRIGGER bridge_quote_notes_append_only BEFORE DELETE OR UPDATE ON public.bridge_quote_notes " +
		"FOR EACH ROW EXECUTE FUNCTION public.bridge_quote_notes_refuse_change()": true,
}

type lexState int

const (
	lexNormal lexState = iota
	lexSingle
	lexDouble
	lexDollar
	lexBlockComment
	lexLineComment
)

// Tokens: a word is upper-cased; a quoted identifier is `"` followed by its
// text; a string literal is `'` followed by its raw text, lower-cased.
const (
	tokQuotedIdent = `"`
	tokString      = `'`
)

var restrictKey = regexp.MustCompile(`^\\(un)?restrict [A-Za-z0-9]+$`)

func newRestoreGuard(out io.Writer) *restoreGuard { return &restoreGuard{out: out} }

// Write checks complete lines and forwards the statements that pass. It
// returns the first violation as an error and writes nothing after it.
func (g *restoreGuard) Write(p []byte) (int, error) {
	if g.err != nil {
		return 0, g.err
	}
	data := append(g.partial, p...)
	g.partial = nil
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			g.partial = append([]byte(nil), data...)
			return len(p), nil
		}
		if err := g.line(data[:i+1]); err != nil {
			g.err = err
			return 0, err
		}
		data = data[i+1:]
	}
}

// Close checks what is left at the end of the input: it must end between
// statements.
func (g *restoreGuard) Close() error {
	if g.err != nil {
		return g.err
	}
	if len(g.partial) > 0 {
		last := append(g.partial, '\n')
		g.partial = nil
		if err := g.line(last); err != nil {
			g.err = err
			return err
		}
	}
	switch {
	case g.inCopy:
		g.err = &guardError{"the backup ends inside COPY data"}
	case g.lexer != lexNormal && g.lexer != lexLineComment:
		g.err = &guardError{"the backup ends inside a quoted string or comment"}
	case len(g.tokens) > 0:
		g.err = g.endStatement()
	default:
		g.err = g.flush() // comments only
	}
	return g.err
}

// guardError is a backup the guard refused.
type guardError struct{ msg string }

func (e *guardError) Error() string { return e.msg }

func (g *restoreGuard) fail(format string, args ...interface{}) error {
	return &guardError{fmt.Sprintf("line %d of the backup is not something this restore will run as the database superuser: %s", g.lineNo, fmt.Sprintf(format, args...))}
}

// line handles one complete line (with its newline).
func (g *restoreGuard) line(line []byte) error {
	g.lineNo++
	text := strings.TrimRight(string(line), "\r\n")

	if g.inCopy {
		if text == `\.` {
			g.inCopy = false
		}
		_, err := g.out.Write(line)
		return err
	}

	if g.lexer == lexNormal && len(g.tokens) == 0 && g.depth == 0 && strings.HasPrefix(text, `\`) {
		// Between statements, pg_dump's \restrict and \unrestrict lines are
		// the only meta-commands.
		if !restrictKey.MatchString(text) {
			return g.fail("a psql meta-command")
		}
		g.stmt.Write(line)
		return g.flush()
	}

	start := 0
	for i := 0; i < len(text); i++ {
		from, before := i, g.lexer
		done, err := g.step(text, &i)
		if err != nil {
			return err
		}
		if !done {
			g.addNormalized(before, text[from:min(i+1, len(text))])
			continue
		}
		g.stmt.WriteString(text[start:min(i+1, len(text))])
		start = i + 1
		if err := g.endStatement(); err != nil {
			return err
		}
		if g.inCopy {
			if strings.TrimSpace(text[start:]) != "" {
				return g.fail("text after COPY ... FROM stdin; on the same line")
			}
			break
		}
	}
	// A line comment ends with the line. The line break is text inside a
	// quote and whitespace outside one.
	switch g.lexer {
	case lexSingle, lexDouble, lexDollar:
		g.norm.WriteByte('\n')
	default:
		g.normSpace = true
	}
	if g.lexer == lexLineComment {
		g.lexer = lexNormal
	}
	g.inWord = false
	if start <= len(text) {
		g.stmt.WriteString(text[start:])
	}
	g.stmt.Write(line[len(text):])
	if g.inCopy {
		return g.flush()
	}
	return nil
}

// addNormalized adds the text step just consumed (in state before) to norm.
func (g *restoreGuard) addNormalized(before lexState, piece string) {
	switch before {
	case lexSingle, lexDouble, lexDollar:
		g.norm.WriteString(piece) // quoted text, its closing quote included
		return
	case lexLineComment, lexBlockComment:
		g.normSpace = true
		return
	}
	if g.lexer == lexLineComment || g.lexer == lexBlockComment || strings.TrimSpace(piece) == "" {
		g.normSpace = true
		return
	}
	if g.normSpace && g.norm.Len() > 0 {
		g.norm.WriteByte(' ')
	}
	g.normSpace = false
	g.norm.WriteString(piece)
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}
func isIdentChar(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$' }

// addText appends c to the text of the token being read (a string or a
// quoted identifier), lower-cased.
func (g *restoreGuard) addText(c byte) {
	if last := len(g.tokens) - 1; last >= 0 {
		g.tokens[last] += strings.ToLower(string(c))
	}
}

// step consumes the character at text[*i] (and maybe the next), updating the
// lexer. done is true when a statement ended with this character.
func (g *restoreGuard) step(text string, i *int) (done bool, err error) {
	c := text[*i]
	next := byte(0)
	if *i+1 < len(text) {
		next = text[*i+1]
	}
	switch g.lexer {
	case lexLineComment:
		return false, nil
	case lexBlockComment:
		switch {
		case c == '/' && next == '*':
			g.comment++
			*i++
		case c == '*' && next == '/':
			g.comment--
			*i++
			if g.comment == 0 {
				g.lexer = lexNormal
			}
		}
		return false, nil
	case lexSingle:
		switch {
		case c == '\\' && g.escape && next != 0:
			g.addText(c)
			g.addText(next)
			*i++
		case c == '\'' && next == '\'':
			g.addText(c)
			g.addText(next)
			*i++
		case c == '\'':
			g.lexer, g.escape = lexNormal, false
		default:
			g.addText(c)
		}
		return false, nil
	case lexDouble:
		switch {
		case c == '"' && next == '"':
			g.addText(c)
			g.addText(next)
			*i++
		case c == '"':
			g.lexer = lexNormal
		default:
			g.addText(c)
		}
		return false, nil
	case lexDollar:
		if c == '$' && strings.HasPrefix(text[*i:], g.dollar) {
			*i += len(g.dollar) - 1
			g.lexer = lexNormal
		}
		return false, nil
	}

	// Normal text.
	wasWord := g.inWord
	g.inWord = false
	switch {
	case c == ' ' || c == '\t' || c == '\r' || c == '\f':
	case c == '-' && next == '-':
		g.lexer = lexLineComment
	case c == '/' && next == '*':
		g.lexer, g.comment = lexBlockComment, 1
		*i++
	case c == '\'':
		g.escape = wasWord && len(g.tokens) > 0 && g.tokens[len(g.tokens)-1] == "E"
		g.lexer = lexSingle
		g.tokens = append(g.tokens, tokString)
	case c == '"':
		g.lexer = lexDouble
		g.tokens = append(g.tokens, tokQuotedIdent)
	case c == '$' && !wasWord:
		// A dollar quote, $tag$ or $$ (a parameter like $1 is not one).
		j := *i + 1
		for j < len(text) && isIdentChar(text[j]) && text[j] != '$' {
			j++
		}
		if j < len(text) && text[j] == '$' && (j == *i+1 || isIdentStart(text[*i+1])) {
			g.dollar = text[*i : j+1]
			g.lexer = lexDollar
			g.tokens = append(g.tokens, "$$")
			*i = j
		} else {
			g.tokens = append(g.tokens, "$")
		}
	case c == '\\':
		return false, g.fail("a psql meta-command (a backslash outside a quoted string)")
	case c == '(':
		g.depth++
		g.tokens = append(g.tokens, "(")
	case c == ')':
		if g.depth > 0 {
			g.depth--
		}
		g.tokens = append(g.tokens, ")")
	case c == ';' && g.depth == 0:
		return true, nil
	case isIdentStart(c):
		j := *i
		for j < len(text) && isIdentChar(text[j]) {
			j++
		}
		g.tokens = append(g.tokens, strings.ToUpper(text[*i:j]))
		*i = j - 1
		g.inWord = true
	default:
		g.tokens = append(g.tokens, string(c))
	}
	return false, nil
}

// endStatement checks the statement just ended and forwards it.
func (g *restoreGuard) endStatement() error {
	tokens := g.tokens
	if err := g.checkStatement(tokens, g.norm.String()); err != nil {
		return err
	}
	startsCopy := len(tokens) > 0 && tokens[0] == "COPY"
	if err := g.flush(); err != nil {
		return err
	}
	g.inCopy = startsCopy
	return nil
}

// flush forwards the statement read so far and starts a new one.
func (g *restoreGuard) flush() error {
	_, err := g.out.Write(g.stmt.Bytes())
	g.stmt.Reset()
	g.norm.Reset()
	g.tokens, g.depth, g.lexer, g.inWord, g.normSpace = nil, 0, lexNormal, false, false
	return err
}

// name is a token as a keyword or identifier: a quoted identifier counts as
// the word it spells, so "role" is ROLE.
func tokenName(t string) string {
	if strings.HasPrefix(t, tokQuotedIdent) {
		return strings.ToUpper(t[1:])
	}
	return t
}

// checkStatement checks a statement's top-level tokens; normalized is the
// whole statement as compared with payramSchemaStatements.
func (g *restoreGuard) checkStatement(raw []string, normalized string) error {
	if len(raw) == 0 {
		return nil
	}
	words := make([]string, len(raw))
	for i, t := range raw {
		words[i] = tokenName(t)
	}
	at := func(i int) string {
		if i < len(words) {
			return words[i]
		}
		return ""
	}
	has := func(w string) bool {
		for _, t := range raw[:] {
			if !strings.HasPrefix(t, tokString) && tokenName(t) == w {
				return true
			}
		}
		return false
	}
	countSetConfig := 0
	for i, t := range raw {
		if !strings.HasPrefix(t, tokString) && words[i] == "SET_CONFIG" {
			countSetConfig++
		}
		// U&"..." identifiers spell names with escapes the check cannot read.
		if t == "&" && i+1 < len(raw) && (raw[i+1] == tokQuotedIdent || strings.HasPrefix(raw[i+1], tokQuotedIdent)) && i > 0 && words[i-1] == "U" {
			return g.fail("an identifier written with Unicode escapes")
		}
	}

	first := words[0]
	// Exactly the two SELECTs pg_dump writes, each alone: the call's closing
	// parenthesis ends the statement.
	selectCall := first == "SELECT" && at(1) == "PG_CATALOG" && at(2) == "." && at(4) == "(" && closesAtEnd(raw, 4)
	setConfigForm := selectCall && at(3) == "SET_CONFIG" && len(raw) > 5 && raw[5] == tokString+"search_path"
	if countSetConfig > 0 && !(setConfigForm && countSetConfig == 1) {
		return g.fail("set_config can change the session's role; it is allowed only as the one statement that sets search_path")
	}

	switch first {
	case "SET":
		i := 1
		for at(i) == "LOCAL" || at(i) == "SESSION" {
			i++
		}
		switch at(i) {
		case "ROLE", "AUTHORIZATION", "SESSION_AUTHORIZATION":
			return g.fail("SET %s would change who the restore runs as", strings.ToLower(at(i)))
		}
		return nil
	case "SELECT":
		if selectCall && (at(3) == "SETVAL" || setConfigForm) {
			return nil
		}
		return g.fail("only SELECT pg_catalog.setval(...) and SELECT pg_catalog.set_config('search_path', ...) are allowed")
	case "CREATE":
		i := 1
		if at(i) == "UNIQUE" || at(i) == "UNLOGGED" {
			i++
		}
		switch at(i) {
		case "TABLE", "SEQUENCE", "INDEX":
			return nil
		case "FUNCTION", "TRIGGER":
			if i == 1 && payramSchemaStatements[normalized] {
				return nil
			}
			return g.fail("this %s is not one PayRam's schema creates (a function or trigger passes only when the whole statement, body included, is exactly PayRam's own). Restore this backup by hand with pg_restore or psql", strings.ToLower(at(i)))
		}
	case "ALTER":
		switch at(1) {
		case "TABLE", "SEQUENCE", "INDEX":
			return nil
		}
	case "COMMENT":
		if at(1) == "ON" {
			return nil
		}
	case "COPY":
		// COPY table (columns) FROM stdin: never PROGRAM, a file or TO.
		if has("PROGRAM") || has("TO") || !(has("FROM") && has("STDIN")) {
			return g.fail("only COPY ... FROM stdin is allowed")
		}
		return nil
	}
	return g.fail("%s statements are not allowed: the restore as the database superuser accepts only what pg_dump writes for tables, sequences, indexes, constraints and PayRam's own function and trigger. Restore this backup by hand with pg_restore or psql", strings.ToLower(first))
}

// closesAtEnd reports whether the parenthesis opened at tokens[open] is
// closed by the last token.
func closesAtEnd(tokens []string, open int) bool {
	depth := 0
	for i := open; i < len(tokens); i++ {
		switch tokens[i] {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i == len(tokens)-1
			}
		}
	}
	return false
}

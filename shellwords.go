package shellwords

import (
	"errors"
	"os"
	"strings"
	"unicode"
)

var (
	ParseEnv      bool = false
	ParseBacktick bool = false
	ParseComment  bool = false
)

var errInvalidCmdLine = errors.New("invalid command line string")

func isSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\r', '\n':
		return true
	}
	return false
}

func isEnvNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

// parseEnvName parses the variable reference that follows a '$' at the start
// of s, either NAME or {NAME}. It returns the name and the number of bytes
// consumed, or ok == false if s does not start with a reference.
func parseEnvName(s string) (name string, n int, ok bool) {
	if strings.HasPrefix(s, "{") {
		end := strings.IndexFunc(s[1:], func(r rune) bool { return !isEnvNameRune(r) })
		if end < 0 || s[1+end] != '}' {
			return "", 0, false
		}
		return s[1 : 1+end], end + 2, true
	}
	end := strings.IndexFunc(s, func(r rune) bool { return !isEnvNameRune(r) })
	if end < 0 {
		end = len(s)
	}
	if end == 0 {
		return "", 0, false
	}
	return s[:end], end, true
}

type Parser struct {
	ParseEnv      bool
	ParseBacktick bool
	ParseComment  bool
	Position      int
	Dir           string
	excludedSep   []rune

	// If ParseEnv is true, use this for getenv.
	// If nil, use os.Getenv.
	Getenv func(string) string
}

func NewParser() *Parser {
	return &Parser{
		ParseEnv:      ParseEnv,
		ParseBacktick: ParseBacktick,
		ParseComment:  ParseComment,
		Position:      0,
		Dir:           "",
		excludedSep:   []rune{},
	}
}

type argType int

const (
	argNo argType = iota
	argSingle
	argQuoted
)

// isExcluded checks if separator should be ignored
func (p *Parser) isExcluded(r rune) bool {
	for _, v := range p.excludedSep {
		if v == r {
			return true
		}
	}
	return false
}

// SetExcludeSeparators indicates the parser to ignore provided separators when parsing
// example: parser.SetExcludeSeparators(';','\t')
func (p *Parser) SetExcludeSeparators(r ...rune) {
	p.excludedSep = r
}

// ExcludedSeparators returns excluded separators
func (p *Parser) ExcludedSeparators() []rune {
	return p.excludedSep
}

// parseState names the lexical region the scanner is in. Every state owns the
// characters that mean something inside it and ignores the rest, so a state
// never has to ask "am I also inside a quote?".
type parseState int

const (
	// statePlain is ordinary text between separators: quotes and
	// substitutions may start here, and separators end the command.
	statePlain parseState = iota
	// stateSingle is inside '...', where everything is literal until the
	// closing quote.
	stateSingle
	// stateDouble is inside "...", where $ expansions and backslash
	// escapes are active but separators are plain text.
	stateDouble
	// stateBacktick is inside `...`.
	stateBacktick
	// stateDollar is inside $(...).
	stateDollar
	// stateComment is inside a # comment, up to the end of the line.
	stateComment
)

func (s parseState) String() string {
	switch s {
	case statePlain:
		return "plain"
	case stateSingle:
		return "single"
	case stateDouble:
		return "double"
	case stateBacktick:
		return "backtick"
	case stateDollar:
		return "dollar"
	case stateComment:
		return "comment"
	}
	return "unknown"
}

// parseTrigger names the input event that moves the scanner from one state to
// another. Which trigger is allowed from which state is declared once, in
// stateTransitions, rather than being spread over the scanning code.
type parseTrigger int

const (
	triggerSingleQuote parseTrigger = iota
	triggerDoubleQuote
	triggerBacktick
	triggerDollarParen
	triggerClosingParen
	triggerComment
	triggerNewline
)

func (t parseTrigger) String() string {
	switch t {
	case triggerSingleQuote:
		return "single-quote"
	case triggerDoubleQuote:
		return "double-quote"
	case triggerBacktick:
		return "backtick"
	case triggerDollarParen:
		return "dollar-paren"
	case triggerClosingParen:
		return "closing-paren"
	case triggerComment:
		return "comment"
	case triggerNewline:
		return "newline"
	}
	return "unknown"
}

// stateTransitions is the one table that says how the scanner may move
// between states. A trigger that is absent for a state is not a transition
// (for example ')' in statePlain is not a closing paren at all). Transitions
// are always between plain and one quoting or substitution state, so no two
// quoting states are ever active at once.
var stateTransitions = map[parseState]map[parseTrigger]parseState{
	statePlain: {
		triggerSingleQuote: stateSingle,
		triggerDoubleQuote: stateDouble,
		triggerBacktick:    stateBacktick,
		triggerDollarParen: stateDollar,
		triggerComment:     stateComment,
	},
	stateSingle: {
		triggerSingleQuote: statePlain,
	},
	stateDouble: {
		triggerDoubleQuote: statePlain,
	},
	stateBacktick: {
		triggerBacktick: statePlain,
	},
	stateDollar: {
		triggerClosingParen: statePlain,
	},
	stateComment: {
		triggerNewline: statePlain,
	},
}

// stepInput carries everything a state handler needs about the current rune:
// the rune itself, its byte offset in the line (for $NAME lookups), its rune
// index (for Position), and whether the previous rune was an unquoted '$'.
type stepInput struct {
	r          rune
	idx        int
	i          int
	prevDollar bool
}

type stateHandler func(*scanner, stepInput) error

// stateHandlers dispatches each rune to exactly one state handler.
var stateHandlers = [...]stateHandler{
	statePlain:    (*scanner).stepPlain,
	stateSingle:   (*scanner).stepSingle,
	stateDouble:   (*scanner).stepDouble,
	stateBacktick: (*scanner).stepBacktick,
	stateDollar:   (*scanner).stepDollar,
	stateComment:  (*scanner).stepComment,
}

// scanner is the mutable state shared by the state handlers.
type scanner struct {
	p            *Parser
	line         string
	withQuotedAt bool
	getenv       func(string) string

	state parseState

	args      []string
	quotedAts []int
	buf       []byte
	quotedAt  int
	got       argType

	// backtick collects the body of the substitution being scanned.
	backtick []byte

	// Whether the pending token contains any quoted or escaped character.
	tokenQuoted bool
	// Whether the pending token contains output of a command substitution
	// or an environment variable expansion.
	substituted bool
	// Whether every word so far was an assignment, so the pending token is
	// still in assignment position. Only tracked when withQuotedAt is true.
	assignPos bool

	escaped     bool
	afterDollar bool

	// Byte offset in line up to which characters were already consumed.
	skip int

	pos  int
	stop bool
	err  error
}

func (p *Parser) Parse(line string) ([]string, error) {
	args, _, err := p.parse(line, false)
	return args, err
}

// parse splits line into words. If withQuotedAt is true, it also reports
// for each word the byte offset of its first character that came from
// quoting, escaping or an expansion, or -1 if the whole word is plain text.
func (p *Parser) parse(line string, withQuotedAt bool) ([]string, []int, error) {
	getenv := p.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	s := &scanner{
		p:            p,
		line:         line,
		withQuotedAt: withQuotedAt,
		getenv:       getenv,
		state:        statePlain,
		args:         make([]string, 0, 1+len(line)/8),
		buf:          make([]byte, 0, len(line)),
		quotedAt:     -1,
		assignPos:    withQuotedAt,
		pos:          -1,
	}

	s.scan()
	if s.err != nil {
		return nil, nil, s.err
	}

	s.flush()

	if s.escaped {
		return nil, nil, errInvalidCmdLine
	}
	switch s.state {
	case stateSingle, stateDouble, stateBacktick, stateDollar:
		return nil, nil, errInvalidCmdLine
	}

	p.Position = s.pos

	return s.args, s.quotedAts, nil
}

// scan drives the state machine: each rune goes to the handler of the current
// state, and handlers move between states only through transition, so the
// table is the single place a legal move is declared.
func (s *scanner) scan() {
	i := -1
	for idx, r := range s.line {
		i++
		if err := s.step(idx, r, i); err != nil {
			s.err = err
			return
		}
		if s.stop {
			return
		}
	}
}

// step feeds one rune to the handler of the current state.
func (s *scanner) step(idx int, r rune, i int) error {
	if idx < s.skip {
		return nil
	}

	in := stepInput{r: r, idx: idx, i: i, prevDollar: s.afterDollar}
	s.afterDollar = false

	if s.escaped {
		s.consumeEscape(r)
		return nil
	}

	return stateHandlers[s.state](s, in)
}

// transition moves to the state declared for trigger t in the current state.
// The table is exhaustive for every trigger each handler can emit, so a miss
// means the scanner is in a state it could not produce.
func (s *scanner) transition(t parseTrigger) error {
	next, ok := stateTransitions[s.state][t]
	if !ok {
		return errInvalidCmdLine
	}
	s.state = next
	return nil
}

func (s *scanner) markQuoted() {
	if s.quotedAt < 0 {
		s.quotedAt = len(s.buf)
	}
}

// appendWord adds r to the pending word and, inside a substitution, to the
// command text that will be run when the substitution closes.
func (s *scanner) appendWord(r rune) {
	if s.got == argNo {
		s.got = argSingle
	}
	s.buf = append(s.buf, string(r)...)
	if s.state == stateBacktick || s.state == stateDollar {
		s.backtick = append(s.backtick, string(r)...)
	}
}

func (s *scanner) flush() {
	if s.got == argQuoted || (s.got != argNo && len(s.buf) > 0) {
		s.args = append(s.args, string(s.buf))
		if s.withQuotedAt {
			s.quotedAts = append(s.quotedAts, s.quotedAt)
			if s.assignPos && !isAssignment(string(s.buf), s.quotedAt) {
				s.assignPos = false
			}
		}
	}
	s.buf = s.buf[:0]
	s.got = argNo
	s.tokenQuoted = false
	s.substituted = false
	s.quotedAt = -1
}

// consumeEscape handles the rune after a backslash. Inside a substitution the
// backslash is kept for the shell; elsewhere \t and \n are translated.
func (s *scanner) consumeEscape(r rune) {
	s.escaped = false
	s.tokenQuoted = true
	s.markQuoted()
	if s.state == stateBacktick || s.state == stateDollar {
		s.buf = append(s.buf, '\\')
		s.buf = append(s.buf, string(r)...)
		s.backtick = append(s.backtick, '\\')
		s.backtick = append(s.backtick, string(r)...)
		if s.got == argNo {
			s.got = argSingle
		}
		return
	}
	if r == 't' {
		r = '\t'
	}
	if r == 'n' {
		r = '\n'
	}
	s.buf = append(s.buf, string(r)...)
	if s.got == argNo {
		s.got = argSingle
	}
}

// expandEnv expands the $NAME, ${NAME} or $(...) reference at line[idx:].
// It reports false when the '$' does not start a reference, so the caller can
// treat it as a literal. It never interprets the expansion result as syntax:
// the value is split on spaces outside double quotes and appended verbatim.
func (s *scanner) expandEnv(idx int, inDouble bool) bool {
	name, n, ok := parseEnvName(s.line[idx+1:])
	if !ok {
		return false
	}
	s.skip = idx + 1 + n
	value := s.getenv(name)
	// A shell does not split the value of an assignment, so
	// FOO=$X stays one word even if X contains spaces.
	inAssignment := s.assignPos && isAssignment(string(s.buf), s.quotedAt)
	// Even an empty expansion keeps the word from being an
	// assignment, as in a shell.
	s.markQuoted()
	if inDouble || inAssignment {
		s.buf = append(s.buf, value...)
	} else {
		// Split the value into fields, but never interpret its
		// contents as shell syntax.
		for _, c := range value {
			if isSpace(c) && !s.p.isExcluded(c) {
				s.flush()
				// The rest of the token still comes from a word
				// with an expansion before it, so it can never
				// be an assignment: ${X}A=1 with X=" ".
				s.quotedAt = 0
				continue
			}
			s.markQuoted()
			s.buf = append(s.buf, string(c)...)
			if s.got == argNo {
				s.got = argSingle
			}
		}
	}
	s.substituted = true
	return true
}

// stopAt ends parsing at a command separator. A run of digits right before an
// input or output redirect is the file descriptor, not an argument.
func (s *scanner) stopAt(in stepInput) {
	if (in.r == '>' || in.r == '<') && len(s.buf) > 0 && !s.tokenQuoted && !s.substituted {
		isDigits := true
		for _, c := range s.buf {
			if c < '0' || c > '9' {
				isDigits = false
				break
			}
		}
		if isDigits {
			in.i -= len(s.buf)
			s.got = argNo
		}
	}
	s.pos = in.i
	s.stop = true
}

// stepPlain handles ordinary text. Quotes and substitutions open here, and a
// command separator ends the parse. A ')' or a '(' not preceded by '$' is a
// syntax error, which is what keeps a bare ')' from ever opening a
// substitution.
func (s *scanner) stepPlain(in stepInput) error {
	r := in.r

	if r == '\\' {
		s.escaped = true
		return nil
	}

	if s.p.isExcluded(r) {
		s.appendWord(r)
		return nil
	}

	if isSpace(r) {
		s.flush()
		return nil
	}

	switch r {
	case '`':
		s.backtick = s.backtick[:0]
		if s.p.ParseBacktick {
			// The word is quoted from the '`' on, whether the
			// substitution turns out empty or not.
			s.markQuoted()
		}
		if err := s.transition(triggerBacktick); err != nil {
			return err
		}
		if !s.p.ParseBacktick {
			// Backtick substitution is disabled, so keep the
			// backquote as literal word text.
			s.appendWord(r)
		}
		return nil

	case ')':
		// No substitution is open in the plain state, so a bare ')'
		// is a syntax error.
		return errInvalidCmdLine

	case '(':
		if !in.prevDollar {
			return errInvalidCmdLine
		}
		if err := s.transition(triggerDollarParen); err != nil {
			return err
		}
		if s.p.ParseBacktick && s.quotedAt < 0 {
			s.quotedAt = len(s.buf) - 1
		}
		// The '(' belongs to the word; the body is collected in
		// s.backtick and replaced when the substitution closes.
		s.buf = append(s.buf, '(')
		return nil

	case '"':
		s.markQuoted()
		s.tokenQuoted = true
		return s.transition(triggerDoubleQuote)

	case '\'':
		s.markQuoted()
		s.tokenQuoted = true
		return s.transition(triggerSingleQuote)

	case ';', '&', '|', '<', '>':
		s.stopAt(in)
		return nil

	case '$':
		if s.p.ParseEnv && s.expandEnv(in.idx, false) {
			return nil
		}
		s.appendWord(r)
		s.afterDollar = true
		return nil

	case '#':
		if s.p.ParseComment && s.got == argNo && !s.substituted {
			return s.transition(triggerComment)
		}
		s.appendWord(r)
		return nil
	}

	s.appendWord(r)
	return nil
}

// stepSingle handles '...'. Only the closing quote and the line-level escape
// for the backslash itself are special; everything else is literal text.
func (s *scanner) stepSingle(in stepInput) error {
	r := in.r

	if r == '\\' {
		s.appendWord(r)
		return nil
	}
	if s.p.isExcluded(r) {
		s.appendWord(r)
		return nil
	}
	if isSpace(r) {
		s.appendWord(r)
		return nil
	}
	if r == '\'' {
		s.got = argQuoted
		s.markQuoted()
		s.tokenQuoted = true
		return s.transition(triggerSingleQuote)
	}

	s.appendWord(r)
	return nil
}

// stepDouble handles "...", where escapes and $ expansions are active but
// separators, quotes and backticks are literal.
func (s *scanner) stepDouble(in stepInput) error {
	r := in.r

	if r == '\\' {
		s.escaped = true
		return nil
	}
	if s.p.isExcluded(r) {
		s.appendWord(r)
		return nil
	}
	if isSpace(r) {
		s.appendWord(r)
		return nil
	}

	switch r {
	case '"':
		s.got = argQuoted
		s.markQuoted()
		s.tokenQuoted = true
		return s.transition(triggerDoubleQuote)

	case '$':
		if s.p.ParseEnv && s.expandEnv(in.idx, true) {
			return nil
		}
		s.appendWord(r)
		return nil
	}

	s.appendWord(r)
	return nil
}

// stepBacktick handles `...`. The body is collected until the closing
// backquote, and only then, if backtick parsing is enabled, is it run.
func (s *scanner) stepBacktick(in stepInput) error {
	r := in.r

	if r == '\\' {
		s.escaped = true
		return nil
	}
	if s.p.isExcluded(r) {
		s.appendWord(r)
		return nil
	}
	if isSpace(r) {
		s.appendWord(r)
		return nil
	}

	if r == '`' {
		if s.p.ParseBacktick {
			out, err := shellRun(string(s.backtick), s.p.Dir)
			if err != nil {
				return err
			}
			s.buf = append(s.buf[:len(s.buf)-len(s.backtick)], out...)
			s.substituted = true
		}
		s.backtick = s.backtick[:0]
		if err := s.transition(triggerBacktick); err != nil {
			return err
		}
		if !s.p.ParseBacktick {
			// Backtick substitution is disabled, so the pair of
			// backquotes is literal word text.
			s.appendWord(r)
		}
		return nil
	}

	s.appendWord(r)
	return nil
}

// stepDollar handles $(...). The body is collected until the closing paren,
// and only then, if backtick parsing is enabled, is it run. A '(' inside is
// not a valid nested substitution. When substitution parsing is disabled, the
// closing ')' is kept in the word as literal text.
func (s *scanner) stepDollar(in stepInput) error {
	r := in.r

	if r == '\\' {
		s.escaped = true
		return nil
	}
	if s.p.isExcluded(r) {
		s.appendWord(r)
		return nil
	}
	if isSpace(r) {
		s.appendWord(r)
		return nil
	}

	switch r {
	case ')':
		if s.p.ParseBacktick {
			out, err := shellRun(string(s.backtick), s.p.Dir)
			if err != nil {
				return err
			}
			// Defensive guard: a valid $(...) implies the buffer
			// holds the "$(" prefix plus the collected body.
			if len(s.buf) < len(s.backtick)+2 {
				return errInvalidCmdLine
			}
			s.buf = append(s.buf[:len(s.buf)-len(s.backtick)-2], out...)
			s.substituted = true
		} else {
			s.buf = append(s.buf, ')')
			if s.got == argNo {
				s.got = argSingle
			}
		}
		s.backtick = s.backtick[:0]
		return s.transition(triggerClosingParen)

	case '(':
		return errInvalidCmdLine
	}

	s.appendWord(r)
	return nil
}

// stepComment handles a # comment. Only the newline that ends it is special;
// nothing inside a comment contributes to a word.
func (s *scanner) stepComment(in stepInput) error {
	if in.r == '\n' {
		// Defensive only: a comment can begin just when got == argNo,
		// which is reached solely through flush (which clears this
		// flag), and nothing inside a comment sets it. Kept so the
		// invariant survives if either of those ever changes.
		s.tokenQuoted = false
		return s.transition(triggerNewline)
	}
	return nil
}

func (p *Parser) ParseWithEnvs(line string) (envs []string, args []string, err error) {
	_args, quotedAts, err := p.parse(line, true)
	if err != nil {
		return nil, nil, err
	}
	envs = []string{}
	args = []string{}
	parsingEnv := true
	for i, arg := range _args {
		if parsingEnv && isAssignment(arg, quotedAts[i]) {
			envs = append(envs, arg)
		} else {
			if parsingEnv {
				parsingEnv = false
			}
			args = append(args, arg)
		}
	}
	return envs, args, nil
}

// isAssignment reports whether word, whose first quoted, escaped or expanded
// byte is at quotedAt (-1 if none), is a NAME=value assignment. Only a word
// whose name and '=' are plain text is one; "A=1", A\=1 or the result of an
// expansion is an ordinary word.
func isAssignment(word string, quotedAt int) bool {
	return isEnv(word) && (quotedAt < 0 || quotedAt > strings.IndexByte(word, '='))
}

func isEnv(arg string) bool {
	i := strings.IndexByte(arg, '=')
	if i <= 0 {
		return false
	}
	for j := 0; j < i; j++ {
		c := arg[j]
		if c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || (j > 0 && '0' <= c && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func Parse(line string) ([]string, error) {
	return NewParser().Parse(line)
}

func ParseWithEnvs(line string) (envs []string, args []string, err error) {
	return NewParser().ParseWithEnvs(line)
}

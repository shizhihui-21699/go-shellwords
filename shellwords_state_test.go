package shellwords

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

// allStates and allTriggers are the complete domain of the transition table.
var allStates = []parseState{
	statePlain, stateSingle, stateDouble, stateBacktick, stateDollar, stateComment,
}

var allTriggers = []parseTrigger{
	triggerSingleQuote, triggerDoubleQuote, triggerBacktick,
	triggerDollarParen, triggerClosingParen, triggerComment, triggerNewline,
}

// TestStateTransitionTable pins the transition table itself. The expected map
// is the authored contract: plain text may open any quoting or substitution
// state or start a comment, and each of those states returns to plain through
// exactly one closing trigger. A change here must be deliberate.
func TestStateTransitionTable(t *testing.T) {
	want := map[parseState]map[parseTrigger]parseState{
		statePlain: {
			triggerSingleQuote: stateSingle,
			triggerDoubleQuote: stateDouble,
			triggerBacktick:    stateBacktick,
			triggerDollarParen: stateDollar,
			triggerComment:     stateComment,
		},
		stateSingle:   {triggerSingleQuote: statePlain},
		stateDouble:   {triggerDoubleQuote: statePlain},
		stateBacktick: {triggerBacktick: statePlain},
		stateDollar:   {triggerClosingParen: statePlain},
		stateComment:  {triggerNewline: statePlain},
	}

	if !reflect.DeepEqual(stateTransitions, want) {
		t.Fatalf("state transition table changed:\n got %#v\nwant %#v", stateTransitions, want)
	}

	// Every state must be listed, no state may transition to itself, and
	// only the plain state may open a quoting or substitution state:
	// quoting states return to plain and never nest.
	for _, from := range allStates {
		for _, to := range stateTransitions[from] {
			if to == from {
				t.Errorf("%v: transition to itself", from)
			}
			if from != statePlain && to != statePlain {
				t.Errorf("%v: transition into %v rather than back to plain", from, to)
			}
		}
	}
}

// TestStateTransitionRejectsUndeclared checks that a trigger absent from the
// table is a parse error and leaves the state untouched. This is what keeps a
// bare ')' (closing-paren outside stateDollar) from ever being taken as a
// substitution close.
func TestStateTransitionRejectsUndeclared(t *testing.T) {
	for _, from := range allStates {
		for _, trig := range allTriggers {
			s := &scanner{state: from}
			err := s.transition(trig)

			to, declared := stateTransitions[from][trig]
			if declared {
				if err != nil {
					t.Errorf("transition(%v, %v): unexpected error %v", from, trig, err)
				}
				if s.state != to {
					t.Errorf("transition(%v, %v): state %v, want %v", from, trig, s.state, to)
				}
				continue
			}
			if err != errInvalidCmdLine {
				t.Errorf("transition(%v, %v): error %v, want %v", from, trig, err, errInvalidCmdLine)
			}
			if s.state != from {
				t.Errorf("transition(%v, %v): state changed to %v on rejection", from, trig, s.state)
			}
		}
	}
}

// TestStateHandlersCoverAllStates checks that each state has a handler and that
// the state and trigger names are stable, since tests and diagnostics use them.
func TestStateHandlersCoverAllStates(t *testing.T) {
	if len(stateHandlers) != len(allStates) {
		t.Fatalf("stateHandlers has %d entries, want %d", len(stateHandlers), len(allStates))
	}
	for i, h := range stateHandlers {
		if h == nil {
			t.Errorf("no handler for state %v", parseState(i))
		}
	}

	wantStates := map[parseState]string{
		statePlain: "plain", stateSingle: "single", stateDouble: "double",
		stateBacktick: "backtick", stateDollar: "dollar", stateComment: "comment",
	}
	for st, name := range wantStates {
		if got := st.String(); got != name {
			t.Errorf("%d.String() = %q, want %q", int(st), got, name)
		}
	}

	wantTriggers := map[parseTrigger]string{
		triggerSingleQuote: "single-quote", triggerDoubleQuote: "double-quote",
		triggerBacktick: "backtick", triggerDollarParen: "dollar-paren",
		triggerClosingParen: "closing-paren", triggerComment: "comment",
		triggerNewline: "newline",
	}
	for tr, name := range wantTriggers {
		if got := tr.String(); got != name {
			t.Errorf("%d.String() = %q, want %q", int(tr), got, name)
		}
	}
}

// stepThrough mirrors scan, but records the state each rune is interpreted in
// (before that rune's transitions), so a test can assert the exact path the
// machine took. The parser fixtures keep command execution off; the state path
// does not depend on it.
func stepThrough(t *testing.T, line string, flags Parser) []parseState {
	t.Helper()
	getenv := func(string) string { return "" }
	s := &scanner{
		p:        &flags,
		line:     line,
		getenv:   getenv,
		state:    statePlain,
		args:     make([]string, 0, 1+len(line)/8),
		buf:      make([]byte, 0, len(line)),
		quotedAt: -1,
		pos:      -1,
	}

	var path []parseState
	i := -1
	for idx, r := range line {
		i++
		path = append(path, s.state)
		if err := s.step(idx, r, i); err != nil {
			s.err = err
			break
		}
		if s.stop {
			break
		}
	}
	return path
}

// TestStatePathPerRune asserts that each character is interpreted by exactly
// the state it belongs to: a quote character inside another quote does not
// change state, separators inside quotes do not end the word, and closing
// characters return to plain.
func TestStatePathPerRune(t *testing.T) {
	// Command execution is off, so no shell is run; the states a rune moves
	// through are the same either way.
	on := Parser{ParseComment: true}

	tests := []struct {
		name  string
		line  string
		flags Parser
		want  []parseState
	}{
		{
			name: "plain stays plain",
			line: "abc",
			want: []parseState{statePlain, statePlain, statePlain},
		},
		{
			name: "single quote is literal inside",
			line: `a'b"c'd`,
			want: []parseState{
				statePlain, statePlain, stateSingle, stateSingle, stateSingle, stateSingle, statePlain,
			},
		},
		{
			name: "double quote is literal inside",
			line: `a"b'c"d`,
			want: []parseState{
				statePlain, statePlain, stateDouble, stateDouble, stateDouble, stateDouble, statePlain,
			},
		},
		{
			name:  "separator does not leave a quote state",
			line:  `"a;b"c`,
			flags: Parser{},
			want: []parseState{
				statePlain, stateDouble, stateDouble, stateDouble, stateDouble, statePlain,
			},
		},
		{
			name:  "dollar paren opens on (' and closes on )",
			line:  "$(x)",
			flags: on,
			want:  []parseState{statePlain, statePlain, stateDollar, stateDollar},
		},
		{
			name:  "backtick opens and closes on backquote",
			line:  "`x`",
			flags: on,
			want:  []parseState{statePlain, stateBacktick, stateBacktick},
		},
		{
			name:  "backquote and dollars are literal inside double quotes",
			line:  "\"`$(#`\"",
			flags: on,
			want: []parseState{
				statePlain, stateDouble, stateDouble, stateDouble, stateDouble, stateDouble, stateDouble,
			},
		},
		{
			name:  "comment runs to the newline",
			line:  "a #x\nb",
			flags: on,
			want:  []parseState{statePlain, statePlain, statePlain, stateComment, stateComment, statePlain},
		},
		{
			name:  "hash inside a word is not a comment",
			line:  "a#b",
			flags: on,
			want:  []parseState{statePlain, statePlain, statePlain},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stepThrough(t, tt.line, tt.flags)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("state path for %q:\n got %v\nwant %v", tt.line, got, tt.want)
			}
		})
	}
}

// TestBareClosingParenNeverEntersSubstitution drives the table's most
// security-relevant gap: closing-paren has no source in the plain state, so
// the machine rejects it before any command can run.
func TestBareClosingParenNeverEntersSubstitution(t *testing.T) {
	p := Parser{ParseBacktick: true}
	saw := stepThrough(t, "a)b", p)
	for i, st := range saw {
		if st == stateDollar {
			t.Fatalf("bare ')' at %d entered stateDollar: path %v", i, saw)
		}
	}

	parser := NewParser()
	parser.ParseBacktick = true
	if _, err := parser.Parse("a)b"); err != errInvalidCmdLine {
		t.Fatalf("Parse(%q) error = %v, want %v", "a)b", err, errInvalidCmdLine)
	}
}

// TestSubstitutionRunsOnlyOnClose checks that the command is executed when the
// substitution state closes, never earlier and never when the line ends with
// the substitution still open. Each command creates a file, so any execution
// is observable.
func TestSubstitutionRunsOnlyOnClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh syntax")
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")

	run := func(line string) error {
		p := NewParser()
		p.ParseBacktick = true
		p.Dir = dir
		_, err := p.Parse(line)
		return err
	}

	// Unclosed substitution: the state never closes, so nothing may run.
	for _, line := range []string{
		"echo $(touch " + marker,
		"echo `touch " + marker,
	} {
		if err := run(line); err == nil {
			t.Fatalf("Parse(%q): expected an error", line)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("Parse(%q) ran the command before the substitution closed", line)
		}
	}

	// A closed substitution does run.
	if err := run("echo $(touch " + marker + ")"); err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("closed substitution did not run: %v", err)
	}
}

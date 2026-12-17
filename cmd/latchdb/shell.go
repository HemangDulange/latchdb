package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/pgerr"
)

const shellHelp = `SQL statements end with a semicolon. Other commands:
  .tables         list tables
  .schema TABLE   show the columns and indexes of a table
  .timing         switch timing on or off
  .read FILE      run the statements in a file
  .help           show this help
  .quit           leave
`

type repl struct {
	s      *engine.Session
	out    io.Writer
	timing bool
}

func shell(args []string) error {
	f := newFlags("shell")
	command := f.String("c", "", "run these statements and exit")
	if err := f.Parse(args); err != nil {
		return err
	}
	e, disk, err := f.open(false)
	if err != nil {
		return err
	}
	defer disk.Unlock()
	r := &repl{s: e.NewSession(), out: os.Stdout}
	r.s.Notice = func(m string) { fmt.Fprintln(os.Stderr, "NOTICE:", m) }
	if *command != "" {
		err = r.run(*command)
	} else {
		st, serr := os.Stdin.Stat()
		interactive := serr == nil && st.Mode()&os.ModeCharDevice != 0
		if interactive {
			fmt.Println("LatchDB shell. Type .help for help.")
		}
		err = r.loop(os.Stdin, interactive)
	}
	r.s.Close()
	return errors.Join(err, e.Close())
}

// loop reads statements until the end of the input. Errors are shown and do not
// end it, but if nobody is watching, the last one decides the exit status.
func (r *repl) loop(in io.Reader, interactive bool) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(nil, 64<<20)
	var pending strings.Builder
	var failed error
	for {
		if interactive {
			if pending.Len() == 0 {
				fmt.Fprint(r.out, "latchdb> ")
			} else {
				fmt.Fprint(r.out, "    ...> ")
			}
		}
		if !sc.Scan() {
			break
		}
		line := sc.Text()
		if pending.Len() == 0 && strings.HasPrefix(strings.TrimSpace(line), ".") {
			quit, err := r.meta(strings.Fields(line))
			if quit {
				return nil
			}
			if err != nil {
				fmt.Fprintln(r.out, "ERROR:", err)
				failed = err
			}
			continue
		}
		pending.WriteString(line + "\n")
		if strings.HasSuffix(strings.TrimSpace(line), ";") && !unfinished(pending.String()) {
			if err := r.run(pending.String()); err != nil {
				failed = err
				if interactive {
					failed = nil
				}
			}
			pending.Reset()
		}
	}
	if strings.TrimSpace(pending.String()) != "" {
		failed = r.run(pending.String())
	}
	if interactive {
		fmt.Fprintln(r.out)
		return sc.Err()
	}
	return errors.Join(sc.Err(), failed)
}

// unfinished reports whether a semicolon at the end of a line is inside of a
// string or comment.
func unfinished(s string) bool {
	_, err := engine.Parse(s)
	return err != nil && strings.HasPrefix(pgerr.From(err).Message, "unterminated")
}

func (r *repl) meta(words []string) (quit bool, err error) {
	switch words[0] {
	case ".quit", ".exit":
		return true, nil
	case ".help":
		fmt.Fprint(r.out, shellHelp)
	case ".timing":
		r.timing = !r.timing
		fmt.Fprintln(r.out, "timing is", map[bool]string{true: "on", false: "off"}[r.timing])
	case ".tables":
		return false, r.run("SELECT name FROM latch_relations WHERE kind = 'table' ORDER BY name")
	case ".schema":
		if len(words) != 2 {
			return false, errors.New("usage: .schema TABLE")
		}
		name := "'" + strings.ReplaceAll(words[1], "'", "''") + "'"
		if err := r.run(`SELECT c.name, c.type, c.not_null, c.default_expr FROM latch_columns c JOIN latch_relations r ON r.file = c.relation
			WHERE r.kind = 'table' AND r.name = ` + name + ` ORDER BY c.position`); err != nil {
			return false, err
		}
		return false, r.run(`SELECT i.name AS index, i.is_unique, i.is_primary, c.position, c.name AS column, c.descending
			FROM latch_relations t JOIN latch_relations i ON i.parent = t.file JOIN latch_columns c ON c.relation = i.file
			WHERE t.name = ` + name + ` ORDER BY i.name, c.position`)
	case ".read":
		if len(words) != 2 {
			return false, errors.New("usage: .read FILE")
		}
		b, err := os.ReadFile(words[1])
		if err != nil {
			return false, err
		}
		return false, r.run(string(b))
	default:
		return false, fmt.Errorf("unknown command %s; type .help for help", words[0])
	}
	return false, nil
}

// run runs statements one by one, each in its own transaction unless BEGIN says
// otherwise, and prints the results.
func (r *repl) run(query string) error {
	stmts, err := engine.Parse(query)
	if err != nil {
		r.fail(query, err)
		return err
	}
	for _, p := range stmts {
		start := time.Now()
		t, err := r.s.Run(p)
		if err != nil {
			r.fail(query, err)
			return err
		}
		r.print(t)
		if r.timing {
			fmt.Fprintf(r.out, "Time: %.3f ms\n", float64(time.Since(start).Microseconds())/1000)
		}
	}
	return nil
}

// fail prints an error with a marker under its position.
func (r *repl) fail(query string, err error) {
	e := pgerr.From(err)
	fmt.Fprintf(r.out, "ERROR %s: %s\n", e.Code, e.Message)
	if chars := []rune(query); e.Position > 0 && e.Position <= len(chars)+1 {
		at := e.Position - 1
		from, to := at, at
		for from > 0 && chars[from-1] != '\n' {
			from--
		}
		for to < len(chars) && chars[to] != '\n' {
			to++
		}
		fmt.Fprintf(r.out, "  %s\n  %s^\n", string(chars[from:to]), strings.Repeat(" ", at-from))
	}
	if e.Detail != "" {
		fmt.Fprintln(r.out, "DETAIL:", e.Detail)
	}
	if e.Hint != "" {
		fmt.Fprintln(r.out, "HINT:", e.Hint)
	}
}

func (r *repl) print(t engine.Table) {
	if t.Cols == nil {
		fmt.Fprintln(r.out, t.Tag)
		return
	}
	w := bufio.NewWriter(r.out)
	defer w.Flush()
	widths := make([]int, len(t.Cols))
	cells := make([][]string, len(t.Rows))
	for i, c := range t.Cols {
		widths[i] = utf8.RuneCountInString(c.Name)
	}
	for i, row := range t.Rows {
		for j, d := range row {
			s := d.String()
			cells[i] = append(cells[i], s)
			for _, line := range strings.Split(s, "\n") {
				widths[j] = max(widths[j], utf8.RuneCountInString(line))
			}
		}
	}
	line := func(vals func(int) string, right bool) {
		for j := range t.Cols {
			s := vals(j)
			pad := strings.Repeat(" ", max(0, widths[j]-utf8.RuneCountInString(s)))
			if j > 0 {
				w.WriteString(" | ")
			}
			switch {
			case right && t.Cols[j].Type.IsNumber():
				w.WriteString(pad + s)
			case j == len(t.Cols)-1:
				w.WriteString(s)
			default:
				w.WriteString(s + pad)
			}
		}
		w.WriteByte('\n')
	}
	line(func(j int) string { return t.Cols[j].Name }, false)
	for j := range t.Cols {
		if j > 0 {
			w.WriteString("-+-")
		}
		w.WriteString(strings.Repeat("-", widths[j]))
	}
	w.WriteByte('\n')
	for _, row := range cells {
		line(func(j int) string { return row[j] }, true)
	}
	plural := "s"
	if len(t.Rows) == 1 {
		plural = ""
	}
	fmt.Fprintf(w, "(%d row%s)\n", len(t.Rows), plural)
}

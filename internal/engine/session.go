package engine

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/HemangDulange/latchdb/internal/catalog"
	"github.com/HemangDulange/latchdb/internal/exec"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/txn"
)

// Session is a connection to the database. It is used by one goroutine at a
// time, apart from Canceled.
type Session struct {
	e        *Engine
	level    txn.Isolation // for new transactions
	settings map[string]string

	tx       *txn.Tx          // nil outside of a transaction
	start    int64            // when tx began, in microseconds
	explicit bool             // started by BEGIN
	failed   bool             // a statement in an explicit transaction failed
	local    *catalog.Catalog // definitions changed by tx itself
	ddl      bool

	// Label names the session's transactions in txn.DB.Transactions.
	Label string
	// Canceled, if set, is polled while a query runs.
	Canceled func() bool
	// Profile makes every query collect what EXPLAIN ANALYZE shows; see
	// Result.Plan.
	Profile bool
	// Notice, if set, receives messages that are not errors.
	Notice func(msg string)
}

// NewSession starts a session.
func (e *Engine) NewSession() *Session {
	return &Session{e: e, settings: map[string]string{}}
}

// Close rolls back an open transaction.
func (s *Session) Close() { s.rollback() }

// Status returns what the protocol calls the transaction status: 'I' for idle,
// 'T' in a transaction and 'E' in a failed one.
func (s *Session) Status() byte {
	switch {
	case s.failed:
		return 'E'
	case s.explicit:
		return 'T'
	}
	return 'I'
}

// Tx returns the current transaction, or nil.
func (s *Session) Tx() *txn.Tx { return s.tx }

func (s *Session) notice(format string, args ...any) {
	if s.Notice != nil {
		s.Notice(fmt.Sprintf(format, args...))
	}
}

// Prepared is a parsed statement.
type Prepared struct {
	SQL    string // the text that positions in errors refer to
	Stmt   sql.Statement
	Params []sql.Type
	Cols   []plan.Column // nil if it returns no rows
}

// Parse splits a query string into statements.
func Parse(query string) ([]*Prepared, error) {
	stmts, err := sql.Parse(query)
	if err != nil {
		return nil, charPos(err, query)
	}
	var out []*Prepared
	for _, st := range stmts {
		out = append(out, &Prepared{SQL: query, Stmt: st})
	}
	return out, nil
}

// charPos turns a byte position in an error into a character position.
func charPos(err error, query string) error {
	if err == nil {
		return nil
	}
	e := *pgerr.From(err)
	if e.Position > 0 && e.Position <= len(query)+1 {
		e.Position = utf8.RuneCountInString(query[:e.Position-1]) + 1
	}
	return &e
}

// begin starts a transaction if there is none.
func (s *Session) begin() {
	if s.tx == nil {
		s.tx = s.e.DB.BeginAs(s.level, s.Label)
		s.tx.Canceled = s.Canceled
		s.start = s.e.opts.Clock()
	}
}

func (s *Session) rollback() {
	if s.tx != nil {
		_ = s.tx.Rollback()
	}
	s.tx, s.explicit, s.failed, s.local, s.ddl = nil, false, false, nil, false
}

func (s *Session) commit() error {
	tx := s.tx
	s.tx, s.explicit, s.failed, s.local, s.ddl = nil, false, false, nil, false
	if tx == nil {
		return nil
	}
	return tx.Commit()
}

// Finish ends what one message from a client has started. Outside of BEGIN that
// commits the statements, or rolls them back if err is an error. Inside, an
// error makes the transaction fail until it is rolled back. Finish returns err,
// or the error from committing.
func (s *Session) Finish(err error) error {
	if s.explicit {
		if err != nil {
			s.failed = true
		}
		return err
	}
	if err != nil {
		s.rollback()
		return err
	}
	return s.commit()
}

// catalog returns the table definitions for the current statement.
func (s *Session) catalog() (*catalog.Catalog, error) {
	if s.local != nil {
		return s.local, nil
	}
	return s.e.Catalog()
}

// table finds a table and locks it until the end of the transaction.
func (s *Session) table(n sql.Name, exclusive bool) (*catalog.Table, error) {
	for {
		cat, err := s.catalog()
		if err != nil {
			return nil, err
		}
		t := cat.Tables[n.Text]
		if t == nil {
			return nil, plan.NoTable(n)
		}
		if t.System {
			return t, nil
		}
		if err := s.tx.Lock(t.File, exclusive); err != nil {
			return nil, err
		}
		// The table may have been changed or dropped before the lock was granted.
		if s.local != nil || cat.Epoch == s.e.DB.Epoch() {
			return t, nil
		}
	}
}

func (s *Session) bind(p *Prepared, params []sql.Type, values []sql.Datum) (*plan.Bound, error) {
	cat, err := s.catalog()
	if err != nil {
		return nil, err
	}
	b := plan.NewBinder(cat, params, values)
	b.Lookup = func(n sql.Name) (*catalog.Table, error) { return s.table(n, false) }
	stmt := p.Stmt
	if x, ok := stmt.(*sql.Explain); ok {
		stmt = x.Stmt
	}
	return b.Bind(stmt)
}

func isQuery(st sql.Statement) bool {
	switch st.(type) {
	case *sql.Select, *sql.Insert, *sql.Update, *sql.Delete, *sql.Explain:
		return true
	}
	return false
}

var explainCols = []plan.Column{{Name: "QUERY PLAN", Type: sql.Text}}

// Describe finds the types of a statement's parameters and results. Params are
// the types the client has given, if any.
func (s *Session) Describe(p *Prepared, params []sql.Type) error {
	p.Params = params
	if !isQuery(p.Stmt) {
		if sh, ok := p.Stmt.(*sql.Show); ok {
			p.Cols = []plan.Column{{Name: sh.Name, Type: sql.Text}}
		}
		return nil
	}
	if s.failed {
		return errFailed()
	}
	s.begin()
	b, err := s.bind(p, params, nil)
	if err != nil {
		return charPos(err, p.SQL)
	}
	p.Params, p.Cols = b.Params, b.Cols
	if _, ok := p.Stmt.(*sql.Explain); ok {
		p.Cols = explainCols
	}
	return nil
}

func errFailed() error {
	return pgerr.New(pgerr.InFailedTransaction, "current transaction is aborted, commands ignored until end of transaction block")
}

// Result is the outcome of a statement. Its rows must be read to the end for
// the statement to take effect.
type Result struct {
	Cols []plan.Column // nil if the statement returns no rows
	cur  *exec.Cursor
	rows []exec.Row
	tag  string
	sql  string
	done func(changed int64) // called once all rows have been read

	plan  *plan.Plan
	stats []plan.Measured
}

// Plan returns the plan of a profiled query as JSON, or "" for others.
func (r *Result) Plan() (string, error) {
	if r.stats == nil {
		return "", nil
	}
	return r.plan.ExplainJSON(r.stats)
}

// Next returns the next row, or nil at the end.
func (r *Result) Next() (exec.Row, error) {
	if r.cur != nil {
		row, err := r.cur.Next()
		if row == nil && err == nil && r.done != nil {
			r.done(r.cur.Affected())
			r.done = nil
		}
		return row, charPos(err, r.sql)
	}
	if len(r.rows) == 0 {
		return nil, nil
	}
	row := r.rows[0]
	r.rows = r.rows[1:]
	return row, nil
}

// Tag returns the command tag, once all rows have been read.
func (r *Result) Tag() string {
	if r.cur != nil && r.tag == "" {
		return r.cur.Tag()
	}
	return r.tag
}

// Close ends the statement early.
func (r *Result) Close() {
	if r.cur != nil {
		r.cur.Close()
	}
}

func textRows(tag string, name string, lines ...string) *Result {
	r := &Result{Cols: []plan.Column{{Name: name, Type: sql.Text}}, tag: tag}
	for _, l := range lines {
		r.rows = append(r.rows, exec.Row{sql.NewText(l)})
	}
	return r
}

// Execute starts a statement with values for its parameters. The caller reads
// the result and then calls Finish.
func (s *Session) Execute(p *Prepared, values []sql.Datum) (*Result, error) {
	r, err := s.execute(p, values)
	return r, charPos(err, p.SQL)
}

func (s *Session) execute(p *Prepared, values []sql.Datum) (*Result, error) {
	if s.failed {
		switch p.Stmt.(type) {
		case *sql.Commit, *sql.Rollback:
			s.rollback()
			return &Result{tag: "ROLLBACK"}, nil
		}
		return nil, errFailed()
	}
	switch st := p.Stmt.(type) {
	case *sql.Begin:
		if s.explicit {
			s.notice("there is already a transaction in progress")
			return &Result{tag: "BEGIN"}, nil
		}
		s.begin()
		if st.Isolation != "" {
			if err := s.tx.SetLevel(isolation(st.Isolation)); err != nil {
				return nil, err
			}
		}
		s.explicit = true
		return &Result{tag: "BEGIN"}, nil
	case *sql.Commit:
		if !s.explicit {
			s.notice("there is no transaction in progress")
		}
		return &Result{tag: "COMMIT"}, s.commit()
	case *sql.Rollback:
		if !s.explicit {
			s.notice("there is no transaction in progress")
		}
		s.rollback()
		return &Result{tag: "ROLLBACK"}, nil
	case *sql.SetTransaction:
		return &Result{tag: "SET"}, s.setTransaction(st)
	case *sql.Set:
		return &Result{tag: "SET"}, s.set(st)
	case *sql.Show:
		v, err := s.show(st.Name)
		if err != nil {
			return nil, err
		}
		return textRows("SHOW", st.Name, v), nil
	case *sql.Deallocate: // prepared statements belong to the protocol layer
		return &Result{tag: "DEALLOCATE"}, nil
	case *sql.Checkpoint:
		return &Result{tag: "CHECKPOINT"}, s.e.DB.Checkpoint()
	case *sql.Vacuum:
		return &Result{tag: "VACUUM"}, s.vacuum(st)
	}
	s.begin()
	switch st := p.Stmt.(type) {
	case *sql.Explain:
		return s.explain(p, st, values)
	case *sql.Select, *sql.Insert, *sql.Update, *sql.Delete:
		b, err := s.bind(p, p.Params, orEmpty(values))
		if err != nil {
			return nil, err
		}
		pl := plan.Build(b, *s.e.plans.Load())
		c := s.context(pl)
		if s.Profile {
			c.Stats = make([]plan.Measured, pl.Nodes)
		}
		r := &Result{Cols: b.Cols, cur: c.Run(), sql: p.SQL, plan: pl, stats: c.Stats}
		if b.Kind != "" {
			e, file := s.e, b.Table.File
			r.done = func(n int64) { e.changed(file, n) }
		}
		return r, nil
	case *sql.Analyze:
		return &Result{tag: "ANALYZE"}, s.analyze(st.Tables)
	}
	return s.define(p.Stmt)
}

func orEmpty(v []sql.Datum) []sql.Datum {
	if v == nil {
		return []sql.Datum{}
	}
	return v
}

func (s *Session) context(p *plan.Plan) *exec.Context {
	if s.e.onPlan != nil {
		s.e.onPlan(p)
	}
	c := &exec.Context{View: s.tx.View(), Plan: p, Temp: s.e.temp, Canceled: s.Canceled}
	c.Start(s.start)
	return c
}

func (s *Session) explain(p *Prepared, st *sql.Explain, values []sql.Datum) (*Result, error) {
	b, err := s.bind(p, p.Params, orEmpty(values))
	if err != nil {
		return nil, err
	}
	pl := plan.Build(b, *s.e.plans.Load())
	var stats []plan.Measured
	var lines []string
	if st.Analyze {
		c := s.context(pl)
		c.Stats = make([]plan.Measured, pl.Nodes)
		began := s.e.opts.Clock()
		cur := c.Run()
		for {
			r, err := cur.Next()
			if err != nil {
				return nil, err
			}
			if r == nil {
				break
			}
		}
		stats = c.Stats
		lines = []string{fmt.Sprintf("Execution Time: %.3f ms", float64(s.e.opts.Clock()-began)/1000)}
	}
	if st.JSON {
		j, err := pl.ExplainJSON(stats)
		if err != nil {
			return nil, err
		}
		return textRows("EXPLAIN", "QUERY PLAN", j), nil
	}
	return textRows("EXPLAIN", "QUERY PLAN", append(pl.Explain(stats), lines...)...), nil
}

func isolation(name string) txn.Isolation {
	if name == "serializable" {
		return txn.Serializable
	}
	return txn.SnapshotIsolation
}

func (s *Session) setTransaction(st *sql.SetTransaction) error {
	if st.Isolation == "" {
		return nil
	}
	if st.Session {
		s.level = isolation(st.Isolation)
		return nil
	}
	if !s.explicit {
		s.notice("SET TRANSACTION can only be used in transaction blocks")
		return nil
	}
	return s.tx.SetLevel(isolation(st.Isolation))
}

// Settings a client may change without effect, because drivers and tools set
// them when they connect, and their values.
var defaults = map[string]string{
	"application_name": "", "client_encoding": "UTF8", "client_min_messages": "notice", "datestyle": "ISO, MDY",
	"extra_float_digits": "1", "intervalstyle": "postgres", "standard_conforming_strings": "on",
	"statement_timeout": "0", "timezone": "UTC", "search_path": "public", "lock_timeout": "0",
	"idle_in_transaction_session_timeout": "0", "bytea_output": "hex", "row_security": "off",
}

func (s *Session) set(st *sql.Set) error {
	switch name := st.Name; name {
	case "default_transaction_isolation", "transaction_isolation":
		level := txn.SnapshotIsolation
		if !st.Default {
			switch strings.ToLower(st.Value) {
			case "serializable":
				level = txn.Serializable
			case "repeatable read", "read committed", "read uncommitted":
			default:
				return pgerr.New(pgerr.InvalidParameterValue, "invalid value for parameter %q: %q", name, st.Value)
			}
		}
		if name == "transaction_isolation" && s.explicit {
			return s.tx.SetLevel(level)
		}
		s.level = level
	case "client_encoding":
		if v := strings.ToLower(st.Value); !st.Default && v != "utf8" && v != "utf-8" && v != "unicode" {
			return pgerr.New(pgerr.InvalidParameterValue, "invalid value for parameter %q: %q", name, st.Value)
		}
	case "server_version", "server_encoding", "integer_datetimes":
		return pgerr.New("55P02", "parameter %q cannot be changed", name)
	default:
		if _, ok := defaults[name]; !ok {
			return pgerr.New(pgerr.UndefinedObject, "unrecognized configuration parameter %q", name)
		}
		if st.Default {
			delete(s.settings, name)
		} else {
			s.settings[name] = st.Value
		}
	}
	return nil
}

func (s *Session) show(name string) (string, error) {
	switch name {
	case "transaction_isolation":
		if s.tx != nil {
			return s.tx.Level().String(), nil
		}
		return s.level.String(), nil
	case "default_transaction_isolation":
		return s.level.String(), nil
	case "server_version":
		return plan.Version, nil
	case "server_encoding":
		return "UTF8", nil
	case "integer_datetimes":
		return "on", nil
	case "tables": // not in PostgreSQL; a convenience for the shell
		cat, err := s.catalog()
		if err != nil {
			return "", err
		}
		var names []string
		for n, t := range cat.Tables {
			if !t.System {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		return strings.Join(names, ", "), nil
	}
	if v, ok := s.settings[name]; ok {
		return v, nil
	}
	if v, ok := defaults[name]; ok {
		return v, nil
	}
	return "", pgerr.New(pgerr.UndefinedObject, "unrecognized configuration parameter %q", name)
}

// Table is a fully read result, for callers that do not need streaming.
type Table struct {
	Cols []plan.Column
	Rows []exec.Row
	Tag  string
}

// Query runs all statements in a string as one unit, like a client's simple
// query, and returns all results. Results before an error are returned too.
func (s *Session) Query(query string) ([]Table, error) {
	stmts, err := Parse(query)
	if err != nil {
		return nil, s.Finish(err)
	}
	var out []Table
	for _, p := range stmts {
		t, err := s.collect(p)
		if err != nil {
			return out, s.Finish(err)
		}
		out = append(out, t)
	}
	return out, s.Finish(nil)
}

// Run runs a single statement, reads its whole result and ends the implicit
// transaction, if there is one.
func (s *Session) Run(p *Prepared) (Table, error) {
	t, err := s.collect(p)
	return t, s.Finish(err)
}

func (s *Session) collect(p *Prepared) (Table, error) {
	r, err := s.Execute(p, nil)
	if err != nil {
		return Table{}, err
	}
	defer r.Close()
	t := Table{Cols: r.Cols}
	for {
		row, err := r.Next()
		if err != nil {
			return Table{}, err
		}
		if row == nil {
			t.Tag = r.Tag()
			return t, nil
		}
		t.Rows = append(t.Rows, append(exec.Row(nil), row...))
	}
}

package pgwire

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/pgerr"
	"github.com/HemangDulange/latchdb/internal/plan"
	"github.com/HemangDulange/latchdb/internal/sql"
)

// maxMessage limits what a client can make the server allocate.
const maxMessage = 64 << 20

// Server accepts connections.
type Server struct {
	e  *engine.Engine
	ln net.Listener

	mu      sync.Mutex
	conns   map[uint32]*conn
	next    uint32
	closing atomic.Bool
	wg      sync.WaitGroup
}

// Listen opens a server on an address, which must be on the loopback interface:
// there are no passwords.
func Listen(e *engine.Engine, addr string) (*Server, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("refusing to listen on %q: LatchDB has no authentication, so it only listens on 127.0.0.1", addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{e: e, ln: ln, conns: map[uint32]*conn{}}, nil
}

// Addr returns the address the server listens on.
func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// Serve accepts connections until Close is called.
func (s *Server) Serve() error {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			if s.closing.Load() {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) { // for example too many open files
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(c)
		}()
	}
}

// Close stops accepting connections, cancels running queries and waits for all
// sessions to end.
func (s *Server) Close() {
	s.closing.Store(true)
	_ = s.ln.Close()
	s.mu.Lock()
	for _, c := range s.conns {
		c.cancel.Store(true)
		_ = c.nc.SetReadDeadline(time.Now()) // wakes it if it is waiting for the client
	}
	s.mu.Unlock()
	s.e.DB.WakeWaiters()
	s.wg.Wait()
}

type conn struct {
	s       *Server
	nc      net.Conn
	r       *bufio.Reader
	w       *bufio.Writer
	out     []byte // the message being built
	id      uint32
	secret  uint32
	cancel  atomic.Bool
	sess    *engine.Session
	stmts   map[string]*prepared
	portals map[string]*portal
	skip    bool // after an error, ignore messages until Sync
}

type prepared struct {
	*engine.Prepared // nil for an empty query
	oids             []uint32
}

type portal struct {
	st      *prepared
	values  []sql.Datum
	formats []bool // binary or not, per result column
	res     *engine.Result
	done    bool
	tag     string
}

func (s *Server) handle(nc net.Conn) {
	c := &conn{s: s, nc: nc, r: bufio.NewReaderSize(nc, 16<<10), w: bufio.NewWriterSize(nc, 32<<10),
		stmts: map[string]*prepared{}, portals: map[string]*portal{}}
	defer nc.Close()
	ok, err := c.startup()
	if !ok || err != nil {
		return
	}
	c.sess = s.e.NewSession()
	c.sess.Canceled = func() bool { return c.cancel.Load() }
	c.sess.Notice = c.notice
	var secret [4]byte
	_, _ = rand.Read(secret[:])
	c.secret = binary.BigEndian.Uint32(secret[:])
	s.mu.Lock()
	s.next++
	c.id = s.next
	s.conns[c.id] = c
	s.mu.Unlock()
	defer func() {
		c.closePortals()
		c.sess.Close()
		s.mu.Lock()
		delete(s.conns, c.id)
		s.mu.Unlock()
	}()
	c.hello()
	err = c.loop()
	if s.closing.Load() {
		c.sendError("FATAL", pgerr.New(pgerr.AdminShutdown, "terminating connection due to administrator command"))
		_ = nc.SetWriteDeadline(time.Now().Add(time.Second))
		_ = c.w.Flush()
	} else if pe := (*pgerr.Error)(nil); errors.As(err, &pe) { // the client broke the protocol
		c.sendError("FATAL", pe)
		_ = c.w.Flush()
	}
}

// startup handles everything before the session: offers of encryption, which
// are declined, requests to cancel a query of another connection, and finally
// the startup message.
func (c *conn) startup() (bool, error) {
	_ = c.nc.SetReadDeadline(time.Now().Add(30 * time.Second))
	defer c.nc.SetReadDeadline(time.Time{})
	for {
		var head [8]byte
		if _, err := io.ReadFull(c.r, head[:]); err != nil {
			return false, err
		}
		n, code := binary.BigEndian.Uint32(head[:]), binary.BigEndian.Uint32(head[4:])
		if n < 8 || n > 10000 {
			return false, errors.New("invalid startup message")
		}
		body := make([]byte, n-8)
		if _, err := io.ReadFull(c.r, body); err != nil {
			return false, err
		}
		switch code {
		case 80877103, 80877104: // SSL, GSS encryption
			if _, err := c.nc.Write([]byte{'N'}); err != nil {
				return false, err
			}
		case 80877102: // cancel
			if len(body) == 8 {
				c.s.cancelQuery(binary.BigEndian.Uint32(body), binary.BigEndian.Uint32(body[4:]))
			}
			return false, nil
		default:
			if code>>16 != 3 {
				c.sendError("FATAL", pgerr.New(pgerr.FeatureNotSupported, "unsupported frontend protocol %d.%d: server supports 3.0", code>>16, code&0xffff))
				return false, c.w.Flush()
			}
			return true, nil
		}
	}
}

func (s *Server) cancelQuery(id, secret uint32) {
	s.mu.Lock()
	c := s.conns[id]
	s.mu.Unlock()
	if c != nil && c.secret == secret {
		c.cancel.Store(true)
		s.e.DB.WakeWaiters()
	}
}

func (c *conn) hello() {
	c.begin('R')
	c.u32(0) // no authentication
	c.end()
	for _, p := range [][2]string{{"server_version", plan.Version}, {"server_encoding", "UTF8"}, {"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"}, {"TimeZone", "UTC"}, {"integer_datetimes", "on"}, {"standard_conforming_strings", "on"}} {
		c.begin('S')
		c.str(p[0])
		c.str(p[1])
		c.end()
	}
	c.begin('K')
	c.u32(c.id)
	c.u32(c.secret)
	c.end()
	c.ready()
}

// --- writing messages ---

func (c *conn) begin(t byte) { c.out = append(c.out[:0], t, 0, 0, 0, 0) }
func (c *conn) u32(v uint32) { c.out = binary.BigEndian.AppendUint32(c.out, v) }
func (c *conn) u16(v uint16) { c.out = binary.BigEndian.AppendUint16(c.out, v) }
func (c *conn) str(s string) { c.out = append(append(c.out, s...), 0) }
func (c *conn) end() {
	binary.BigEndian.PutUint32(c.out[1:], uint32(len(c.out)-1))
	_, _ = c.w.Write(c.out) // an error sticks to the writer and shows at Flush
}

func (c *conn) empty(t byte) {
	c.begin(t)
	c.end()
}

func (c *conn) ready() {
	c.begin('Z')
	c.out = append(c.out, c.sess.Status())
	c.end()
}

func (c *conn) complete(tag string) {
	c.begin('C')
	c.str(tag)
	c.end()
}

func (c *conn) fields(severity string, e *pgerr.Error) {
	field := func(t byte, s string) {
		if s != "" {
			c.out = append(c.out, t)
			c.str(s)
		}
	}
	field('S', severity)
	field('V', severity)
	field('C', e.Code)
	field('M', e.Message)
	field('D', e.Detail)
	field('H', e.Hint)
	if e.Position > 0 {
		field('P', fmt.Sprint(e.Position))
	}
	c.out = append(c.out, 0)
}

func (c *conn) sendError(severity string, err error) {
	c.begin('E')
	c.fields(severity, pgerr.From(err))
	c.end()
}

func (c *conn) notice(msg string) {
	saved := append([]byte(nil), c.out...) // a message may be under construction
	c.begin('N')
	c.fields("NOTICE", &pgerr.Error{Code: "00000", Message: msg})
	c.end()
	c.out = append(c.out[:0], saved...)
}

func (c *conn) rowDescription(cols []plan.Column, formats []bool) {
	c.begin('T')
	c.u16(uint16(len(cols)))
	for i, col := range cols {
		c.str(col.Name)
		c.u32(0) // table
		c.u16(0) // column in the table
		c.u32(oidOf(col.Type))
		c.u16(uint16(sizeOf(col.Type)))
		c.u32(0xffffffff) // type modifier
		f := uint16(0)
		if formats != nil && formats[i] {
			f = 1
		}
		c.u16(f)
	}
	c.end()
}

func (c *conn) dataRow(row []sql.Datum, formats []bool) {
	c.begin('D')
	c.u16(uint16(len(row)))
	for i, d := range row {
		at := len(c.out)
		c.u32(0xffffffff)
		if d.IsNull() {
			continue
		}
		c.out = encode(c.out, d, formats != nil && formats[i])
		binary.BigEndian.PutUint32(c.out[at:], uint32(len(c.out)-at-4))
	}
	c.end()
}

// --- reading messages ---

// body reads the fields of a message. Reading past the end sets bad.
type body struct {
	b   []byte
	bad bool
}

func (b *body) take(n int) []byte {
	if n < 0 || n > len(b.b) {
		b.bad = true
		return nil
	}
	out := b.b[:n]
	b.b = b.b[n:]
	return out
}

func (b *body) u16() int {
	if v := b.take(2); v != nil {
		return int(binary.BigEndian.Uint16(v))
	}
	return 0
}

func (b *body) u32() uint32 {
	if v := b.take(4); v != nil {
		return binary.BigEndian.Uint32(v)
	}
	return 0
}

func (b *body) str() string {
	for i, c := range b.b {
		if c == 0 {
			return string(b.take(i + 1)[:i])
		}
	}
	b.bad = true
	return ""
}

func (b *body) byte() byte {
	if v := b.take(1); v != nil {
		return v[0]
	}
	return 0
}

func violation(format string, args ...any) error {
	return pgerr.New(pgerr.ProtocolViolation, format, args...)
}

// loop handles messages until the client leaves. A returned *pgerr.Error is sent
// to the client before the connection is closed.
func (c *conn) loop() error {
	for {
		if c.r.Buffered() == 0 { // do not keep the client waiting
			if err := c.w.Flush(); err != nil {
				return err
			}
		}
		var head [5]byte
		if _, err := io.ReadFull(c.r, head[:]); err != nil {
			return err
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n < 4 || n > maxMessage {
			return violation("invalid message length %d", n)
		}
		msg := make([]byte, n-4)
		if _, err := io.ReadFull(c.r, msg); err != nil {
			return err
		}
		if c.s.closing.Load() {
			return nil
		}
		b := &body{b: msg}
		if c.skip && head[0] != 'S' && head[0] != 'X' && head[0] != 'Q' {
			continue
		}
		var err error
		switch head[0] {
		case 'Q':
			c.skip = false
			c.simple(b)
		case 'P':
			err = c.parse(b)
		case 'B':
			err = c.bind(b)
		case 'D':
			err = c.describe(b)
		case 'E':
			err = c.execute(b)
		case 'C':
			c.closeNamed(b)
		case 'H':
			err := c.w.Flush()
			if err != nil {
				return err
			}
		case 'S':
			c.sync()
		case 'X':
			return nil
		case 'p', 'd', 'c', 'f': // password and copy messages, sent for nothing
		default:
			return violation("invalid frontend message type %d", head[0])
		}
		if b.bad {
			return violation("invalid message format")
		}
		if err != nil {
			c.sendError("ERROR", err)
			c.failed(err)
			c.skip = true
		}
	}
}

// failed ends the current statement because of an error.
func (c *conn) failed(err error) {
	c.closePortals()
	_ = c.sess.Finish(err)
}

func (c *conn) closePortals() {
	for name, p := range c.portals {
		if p.res != nil {
			p.res.Close()
		}
		delete(c.portals, name)
	}
}

// simple runs a query string. The tag of the last statement, which tells the
// client that its work is done, is only sent after the commit.
func (c *conn) simple(b *body) {
	query := b.str()
	if b.bad {
		return
	}
	c.cancel.Store(false)
	c.closePortals()
	defer c.ready()
	if !utf8.ValidString(query) {
		c.sendError("ERROR", pgerr.New("22021", "invalid byte sequence for encoding \"UTF8\""))
		return
	}
	stmts, err := engine.Parse(query)
	last := ""
	if err == nil && len(stmts) == 0 {
		c.empty('I')
		return
	}
	for _, p := range stmts {
		if last != "" {
			c.complete(last)
			last = ""
		}
		if last, err = c.runSimple(p); err != nil {
			break
		}
	}
	if err = c.sess.Finish(err); err != nil {
		c.sendError("ERROR", err)
		return
	}
	c.complete(last)
}

func (c *conn) runSimple(p *engine.Prepared) (tag string, err error) {
	if d, ok := p.Stmt.(*sql.Deallocate); ok {
		return "DEALLOCATE", c.deallocate(d.Name)
	}
	r, err := c.sess.Execute(p, nil)
	if err != nil {
		return "", err
	}
	defer r.Close()
	if r.Cols != nil {
		c.rowDescription(r.Cols, nil)
	}
	for {
		row, err := r.Next()
		if err != nil {
			return "", err
		}
		if row == nil {
			return r.Tag(), nil
		}
		c.dataRow(row, nil)
	}
}

func (c *conn) deallocate(name string) error {
	if name == "" {
		clear(c.stmts)
		return nil
	}
	if c.stmts[name] == nil {
		return pgerr.New(pgerr.InvalidStatementName, "prepared statement %q does not exist", name)
	}
	delete(c.stmts, name)
	return nil
}

func (c *conn) parse(b *body) error {
	c.cancel.Store(false)
	name, query := b.str(), b.str()
	n := b.u16()
	st := &prepared{}
	var types []sql.Type
	for range n {
		oid := b.u32()
		t, ok := typeOfOID(oid)
		if !ok && !b.bad {
			return pgerr.New(pgerr.UndefinedObject, "type with OID %d is not supported", oid)
		}
		st.oids, types = append(st.oids, oid), append(types, t)
	}
	if b.bad {
		return nil
	}
	if name != "" && c.stmts[name] != nil {
		return pgerr.New(pgerr.DuplicatePreparedStatement, "prepared statement %q already exists", name)
	}
	stmts, err := engine.Parse(query)
	if err != nil {
		return err
	}
	if len(stmts) > 1 {
		return pgerr.New(pgerr.SyntaxError, "cannot insert multiple commands into a prepared statement")
	}
	if len(stmts) == 1 {
		st.Prepared = stmts[0]
		if err := c.sess.Describe(st.Prepared, types); err != nil {
			return err
		}
		for i := len(st.oids); i < len(st.Params); i++ {
			st.oids = append(st.oids, 0)
		}
		for i, t := range st.Params {
			if st.oids[i] == 0 || st.oids[i] == oidUnknown {
				st.oids[i] = oidOf(t)
			}
		}
	}
	c.stmts[name] = st
	c.empty('1')
	return nil
}

// formats expands a list of format codes: none means all text, one stands for
// all, otherwise there is one for each value.
func formats(b *body, n int) ([]bool, error) {
	k := b.u16()
	out := make([]bool, n)
	if k != 0 && k != 1 && k != n {
		return nil, violation("message has %d format codes for %d values", k, n)
	}
	for i := range k {
		v := b.u16()
		if v > 1 {
			return nil, pgerr.New(pgerr.InvalidParameterValue, "unsupported format code: %d", v)
		}
		if k == 1 {
			for j := range out {
				out[j] = v == 1
			}
		} else {
			out[i] = v == 1
		}
	}
	return out, nil
}

func (c *conn) bind(b *body) error {
	c.cancel.Store(false)
	name, stName := b.str(), b.str()
	st := c.stmts[stName]
	if st == nil && !b.bad {
		return pgerr.New(pgerr.InvalidStatementName, "prepared statement %q does not exist", stName)
	}
	if b.bad {
		return nil
	}
	var params []sql.Type
	if st.Prepared != nil {
		params = st.Params
	}
	// The codes come before the number of values, so look ahead.
	ahead := &body{b: b.b}
	k := ahead.u16()
	ahead.take(2 * k)
	n := ahead.u16()
	if ahead.bad {
		b.bad = true
		return nil
	}
	if n != len(params) {
		return violation("bind message supplies %d parameters, but prepared statement %q requires %d", n, stName, len(params))
	}
	fs, err := formats(b, n)
	if err != nil {
		return err
	}
	b.u16()
	p := &portal{st: st, values: make([]sql.Datum, n)}
	for i := range n {
		size := int32(b.u32())
		if size == -1 {
			continue
		}
		v := b.take(int(size))
		if b.bad {
			return nil
		}
		if p.values[i], err = decode(v, params[i], st.oids[i], fs[i]); err != nil {
			return err
		}
	}
	var cols []plan.Column
	if st.Prepared != nil {
		cols = st.Cols
	}
	if p.formats, err = formats(b, len(cols)); err != nil {
		return err
	}
	if old := c.portals[name]; old != nil {
		if name != "" {
			return pgerr.New("42P03", "cursor %q already exists", name)
		}
		if old.res != nil {
			old.res.Close()
		}
	}
	c.portals[name] = p
	c.empty('2')
	return nil
}

func (c *conn) describe(b *body) error {
	kind, name := b.byte(), b.str()
	if b.bad {
		return nil
	}
	var st *prepared
	var fs []bool
	if kind == 'S' {
		if st = c.stmts[name]; st == nil {
			return pgerr.New(pgerr.InvalidStatementName, "prepared statement %q does not exist", name)
		}
		c.begin('t')
		c.u16(uint16(len(st.oids)))
		for _, oid := range st.oids {
			c.u32(oid)
		}
		c.end()
	} else {
		p := c.portals[name]
		if p == nil {
			return pgerr.New(pgerr.InvalidCursorName, "portal %q does not exist", name)
		}
		st, fs = p.st, p.formats
	}
	if st.Prepared == nil || len(st.Cols) == 0 {
		c.empty('n')
		return nil
	}
	c.rowDescription(st.Cols, fs)
	return nil
}

func (c *conn) execute(b *body) error {
	name, limit := b.str(), int(b.u32())
	if b.bad {
		return nil
	}
	p := c.portals[name]
	if p == nil {
		return pgerr.New(pgerr.InvalidCursorName, "portal %q does not exist", name)
	}
	if p.st.Prepared == nil {
		c.empty('I')
		return nil
	}
	if p.done {
		c.complete(p.tag)
		return nil
	}
	if p.res == nil {
		var err error
		if d, ok := p.st.Stmt.(*sql.Deallocate); ok {
			if err := c.deallocate(d.Name); err != nil {
				return err
			}
		}
		if p.res, err = c.sess.Execute(p.st.Prepared, p.values); err != nil {
			return err
		}
	}
	for n := 0; ; n++ {
		if limit > 0 && n == limit {
			c.empty('s') // suspended; the client may ask for more
			return nil
		}
		row, err := p.res.Next()
		if err != nil {
			return err
		}
		if row == nil {
			break
		}
		if len(p.res.Cols) != len(p.formats) {
			return pgerr.New(pgerr.FeatureNotSupported, "cached plan must not change result type")
		}
		c.dataRow(row, p.formats)
	}
	p.done, p.tag = true, p.res.Tag()
	c.complete(p.tag)
	return nil
}

func (c *conn) closeNamed(b *body) {
	kind, name := b.byte(), b.str()
	if b.bad {
		return
	}
	if kind == 'S' {
		delete(c.stmts, name)
	} else if p := c.portals[name]; p != nil {
		if p.res != nil {
			p.res.Close()
		}
		delete(c.portals, name)
	}
	c.empty('3')
}

// sync ends a group of extended-protocol messages, and with it the transaction
// unless the client has started one explicitly.
func (c *conn) sync() {
	if !c.skip && c.sess.Status() == 'I' {
		c.closePortals()
		if err := c.sess.Finish(nil); err != nil {
			c.sendError("ERROR", err)
		}
	} else if c.sess.Status() == 'I' {
		c.closePortals()
	}
	c.skip = false
	c.ready()
}

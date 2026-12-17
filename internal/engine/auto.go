package engine

import (
	"time"

	"github.com/HemangDulange/latchdb/internal/sql"
	"github.com/HemangDulange/latchdb/internal/storage"

	"sync/atomic"
)

// changed notes that rows of a table were written.
func (e *Engine) changed(file storage.FileID, n int64) {
	if n == 0 {
		return
	}
	c, _ := e.changes.LoadOrStore(file, new(atomic.Int64))
	c.(*atomic.Int64).Add(n)
}

// Maintain vacuums and analyzes tables in which many rows have changed, until
// stop is closed. Errors are ignored: the next round tries again.
func (e *Engine) Maintain(every time.Duration, stop <-chan struct{}) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		e.maintainOnce(stop)
	}
}

// maintainOnce vacuums every table where the changed rows exceed 50 plus a fifth
// of the table, the rule PostgreSQL uses too. It returns how many there were.
func (e *Engine) maintainOnce(stop <-chan struct{}) int {
	cat, err := e.Catalog()
	if err != nil {
		return 0
	}
	done := 0
	for name, t := range cat.Tables {
		v, ok := e.changes.Load(t.File)
		if !ok || t.System {
			continue
		}
		rows := 0.0
		if t.Stats != nil {
			rows = t.Stats.Rows
		}
		c := v.(*atomic.Int64)
		n := c.Load()
		if float64(n) < 50+0.2*rows {
			continue
		}
		s := e.NewSession()
		s.Canceled = func() bool {
			select {
			case <-stop:
				return true
			default:
				return false
			}
		}
		if s.vacuum(&sql.Vacuum{Tables: []sql.Name{{Text: name}}, Analyze: true}) == nil {
			c.Add(-n)
			done++
		}
		s.Close()
	}
	return done
}

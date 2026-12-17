package engine

import "testing"

// TestMaintain checks that tables with many changes are vacuumed and analyzed.
func TestMaintain(t *testing.T) {
	s := newSession(t)
	run(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER); CREATE TABLE quiet (id INTEGER); INSERT INTO t SELECT g, 0 FROM generate_series(1, 1000) g; INSERT INTO quiet VALUES (1)")
	for range 3 {
		run(t, s, "UPDATE t SET v = v + 1")
	}
	stop := make(chan struct{})
	if n := s.e.maintainOnce(stop); n != 1 {
		t.Fatalf("%d tables were vacuumed, want 1", n)
	}
	cat, err := s.e.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	if st := cat.Tables["t"].Stats; st == nil || st.Rows != 1000 {
		t.Fatalf("statistics: %+v", st)
	}
	if n, err := cat.Tables["t"].Store.Heap.Check(); err != nil || n != 1000 {
		t.Fatalf("%d row versions are left, want 1000: %v", n, err)
	}
	if n := s.e.maintainOnce(stop); n != 0 {
		t.Fatalf("%d tables were vacuumed again", n)
	}
	run(t, s, "UPDATE t SET v = 0 WHERE id <= 100")
	if n := s.e.maintainOnce(stop); n != 0 {
		t.Fatal("a tenth of the rows should not be enough")
	}
	r, err := s.e.Check()
	if err != nil || len(r.Problems) > 0 {
		t.Fatal(r.Problems, err)
	}
}

package lab

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func exec(t *testing.T, l *Lab, session, q string) Reply {
	t.Helper()
	r := l.Exec(session, q)
	if r.Error != nil {
		t.Fatalf("%s: %+v", q, r.Error)
	}
	return r
}

func TestPullPlug(t *testing.T) {
	for seed := uint64(1); seed <= 30; seed++ {
		l, err := New(seed)
		if err != nil {
			t.Fatal(err)
		}
		exec(t, l, "A", "INSERT INTO accounts VALUES (10, 'kept', 1)")
		exec(t, l, "A", "BEGIN; INSERT INTO accounts VALUES (11, 'open', 2); UPDATE accounts SET balance = 0 WHERE id = 1")
		st, err := l.State()
		if err != nil || len(st.Open) != 1 || len(st.Indexes) != 3 || len(st.Log) == 0 || st.Log[len(st.Log)-1].Durable {
			t.Fatalf("%+v %v", st, err)
		}
		rep, err := l.PullPlug()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, f := range rep.Fates {
			if f.Table == "accounts" {
				got[f.Outcome+" "+f.Row] = f.Why
			}
		}
		for _, want := range []string{"kept 10, kept, 1", "lost 11, open, 2", "lost 1, Ada, 0", "restored 1, Ada, 100", "kept 2, Grace, 250"} {
			if got[want] == "" {
				t.Errorf("seed %d: no row %q in %v", seed, want, got)
			}
		}
		if len(rep.LostRecords) == 0 || len(rep.Replayed) == 0 || rep.LogFound >= rep.LogEnd {
			t.Errorf("seed %d: %d lost and %d replayed records", seed, len(rep.LostRecords), len(rep.Replayed))
		}
		r := exec(t, l, "A", "SELECT count(*), sum(balance) FROM accounts")
		if got := *r.Results[0].Rows[0][0] + " " + *r.Results[0].Rows[0][1]; got != "5 741" {
			t.Errorf("seed %d: after recovery %s", seed, got)
		}
	}
}

func TestBlockedSessionSurvivesCrash(t *testing.T) {
	l, err := New(1)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, l, "A", "BEGIN; UPDATE accounts SET balance = 1 WHERE id = 1")
	done := make(chan Reply)
	go func() { done <- l.Exec("B", "UPDATE accounts SET balance = 2 WHERE id = 1") }()
	for {
		time.Sleep(time.Millisecond)
		st, err := l.State()
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Open) == 2 && st.Open[1].Session == "B" && st.Open[1].Waiting {
			break
		}
	}
	if _, err := l.PullPlug(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.Error == nil {
			t.Fatal("the statement should have failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked session never woke up")
	}
}

func TestPlanAndTree(t *testing.T) {
	l, err := New(1)
	if err != nil {
		t.Fatal(err)
	}
	r := exec(t, l, "A", "SELECT owner FROM accounts WHERE balance > 90 ORDER BY owner")
	if !strings.Contains(r.Results[0].Plan, `"actual"`) || r.Results[0].Total != 3 {
		t.Fatalf("%+v", r.Results[0])
	}
	for i := range 10 {
		exec(t, l, "A", fmt.Sprintf("INSERT INTO parcels SELECT 'extra %d ' || g::text || repeat('x', 40), 1 FROM generate_series(1, 50) g", i))
	}
	st, err := l.State()
	if err != nil {
		t.Fatal(err)
	}
	for _, ix := range st.Indexes {
		if ix.Name == "parcels_pkey" {
			if ix.Height != 2 || len(ix.Nodes) < 4 || ix.Entries != 560 || len(ix.Nodes[0].Children) != len(ix.Nodes)-1 {
				t.Fatalf("%+v", ix)
			}
			if ix.Nodes[1].First == "" {
				t.Fatal("leaf without a key")
			}
			return
		}
	}
	t.Fatal("no index parcels_pkey")
}

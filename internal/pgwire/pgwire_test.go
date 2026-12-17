package pgwire

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/HemangDulange/latchdb/internal/engine"
	"github.com/HemangDulange/latchdb/internal/testseed"
	"github.com/HemangDulange/latchdb/internal/txn"
	"github.com/HemangDulange/latchdb/internal/vfs"
)

// TestProtocolFuzz sends random and damaged messages. The server must survive
// all of them, keep nothing locked, and still answer a proper client.
func TestProtocolFuzz(t *testing.T) {
	rng := testseed.Rand(testseed.Get(t))
	e, _, err := engine.Open(vfs.NewSim(1), engine.Options{Options: txn.Options{PoolPages: 128}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Listen(e, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error)
	go func() { served <- srv.Serve() }()
	url := "postgres://x@" + srv.Addr().String() + "/x?sslmode=disable"
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "CREATE TABLE t (id INTEGER PRIMARY KEY, s TEXT)"); err != nil {
		t.Fatal(err)
	}
	msg := func(typ byte, body string) []byte {
		return append(binary.BigEndian.AppendUint32([]byte{typ}, uint32(len(body)+4)), body...)
	}
	good := [][]byte{
		msg('Q', "SELECT * FROM t\x00"), msg('Q', "BEGIN\x00"), msg('Q', "INSERT INTO t VALUES (1, 'x')\x00"), msg('Q', "ROLLBACK\x00"),
		msg('P', "a\x00INSERT INTO t VALUES ($1, $2)\x00\x00\x00"), msg('P', "\x00SELECT $1 + 1\x00\x00\x01\x00\x00\x00\x17"),
		msg('B', "\x00\x00\x00\x01\x00\x01\x00\x01\x00\x00\x00\x04\x00\x00\x00\x05\x00\x00"), msg('B', "p\x00a\x00\x00\x00\x00\x02\x00\x00\x00\x01\x31\xff\xff\xff\xff\x00\x00"),
		msg('D', "S\x00"), msg('D', "P\x00"), msg('E', "\x00\x00\x00\x00\x00"), msg('E', "p\x00\x00\x00\x00\x01"), msg('C', "Sa\x00"),
		msg('S', ""), msg('S', ""), msg('H', ""), msg('X', ""), msg('Q', "DEALLOCATE ALL\x00"),
	}
	for range 1500 {
		nc, err := net.Dial("tcp", srv.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = nc.Write([]byte("\x00\x00\x00\x08\x00\x03\x00\x00"))
		go io.Copy(io.Discard, nc)
		for range 1 + rng.IntN(15) {
			m := append([]byte(nil), good[rng.IntN(len(good))]...)
			if rng.IntN(4) == 0 {
				m[rng.IntN(len(m))] = byte(rng.Uint32())
			}
			if rng.IntN(10) == 0 {
				m = m[:rng.IntN(len(m)+1)]
			}
			if _, err := nc.Write(m); err != nil {
				break
			}
		}
		nc.Close()
	}
	var n int
	deadline, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := c.Exec(deadline, "DROP TABLE t"); err != nil { // needs every other session to have let go
		t.Fatal(err)
	}
	if err := c.QueryRow(ctx, "SELECT 1").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	srv.Close()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyLoopback(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.168.1.1:0", "example.com:0", "[::]:0"} {
		if _, err := Listen(nil, addr); err == nil {
			t.Errorf("listening on %q should be refused", addr)
		}
	}
}

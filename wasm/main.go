//go:build js && wasm

// Command wasm is the crash lab's engine in the browser. It offers one function,
// latchdb(method, arguments...), which returns a promise of a JSON string.
package main

import (
	"encoding/json"
	"errors"
	"sync"
	"syscall/js"

	"github.com/HemangDulange/latchdb/internal/lab"
)

var (
	current *lab.Lab
	mu      sync.Mutex // held by everything but queries, which may block
)

func call(method string, args []js.Value) (any, error) {
	arg := func(i int) string {
		if i < len(args) {
			return args[i].String()
		}
		return ""
	}
	if method == "exec" {
		mu.Lock()
		l := current
		mu.Unlock()
		if l == nil {
			return nil, errors.New("the lab has not been started")
		}
		return l.Exec(arg(0), arg(1)), nil
	}
	mu.Lock()
	defer mu.Unlock()
	switch method {
	case "start":
		l, err := lab.New(uint64(args[0].Float()))
		current = l
		return "ready", err
	case "state":
		return current.State()
	case "pull":
		return current.PullPlug()
	}
	return nil, errors.New("unknown method " + method)
}

func main() {
	promise := js.Global().Get("Promise")
	js.Global().Set("latchdb", js.FuncOf(func(_ js.Value, args []js.Value) any {
		var exec js.Func
		exec = js.FuncOf(func(_ js.Value, p []js.Value) any {
			resolve, reject := p[0], p[1]
			go func() { // a query may wait for another session
				defer exec.Release()
				out, err := call(args[0].String(), args[1:])
				var b []byte
				if err == nil {
					b, err = json.Marshal(out)
				}
				if err != nil {
					reject.Invoke(js.Global().Get("Error").New(err.Error()))
					return
				}
				resolve.Invoke(string(b))
			}()
			return nil
		})
		return promise.New(exec)
	}))
	js.Global().Call("dispatchEvent", js.Global().Get("Event").New("latchdb-ready"))
	select {}
}

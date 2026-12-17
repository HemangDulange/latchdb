// Command bench measures LatchDB and writes the numbers the documentation uses
// to bench/results. Run it from the root of the repository:
//
//	go run ./bench            # everything
//	go run ./bench -only plans
//	go run ./bench -tables    # the results as Markdown
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"time"
)

// machine describes where numbers were measured.
type machine struct {
	Date, CPU, OS, Go string
	Cores             int
}

func thisMachine() machine {
	m := machine{Date: time.Now().UTC().Format("2006-01-02"), CPU: "unknown", OS: runtime.GOOS + "/" + runtime.GOARCH,
		Go: runtime.Version(), Cores: runtime.NumCPU()}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if name, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "model name" {
				m.CPU = strings.TrimSpace(v)
				break
			}
		}
	}
	return m
}

// save writes a result as JSON and prints it.
func save(name string, v any) error {
	b, err := json.MarshalIndent(struct {
		Machine machine
		Result  any
	}{thisMachine(), v}, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join("bench", "results", name+".json")
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("%s\n%s\n", path, b)
	return nil
}

var benchmarks = []struct {
	name string
	run  func() (any, error)
}{
	{"commits", benchCommits},
	{"reads", benchReads},
	{"recovery", benchRecovery},
	{"plans", plans},
}

func main() {
	only := flag.String("only", "", "run only these benchmarks, separated by commas")
	profile := flag.String("cpuprofile", "", "write a CPU profile to this file")
	tables := flag.Bool("tables", false, "measure nothing, print the committed results as Markdown")
	flag.Parse()
	if *tables {
		s, err := table(filepath.Join("bench", "results"))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Print(s)
		return
	}
	if *profile != "" {
		f, err := os.Create(*profile)
		if err != nil {
			log.Fatal(err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			log.Fatal(err)
		}
		defer pprof.StopCPUProfile()
	}
	if _, err := os.Stat(filepath.Join("bench", "results")); err != nil {
		log.Fatal("run this from the root of the repository: ", err)
	}
	for _, b := range benchmarks {
		if *only != "" && !strings.Contains(","+*only+",", ","+b.name+",") {
			continue
		}
		r, err := b.run()
		if err == nil {
			err = save(b.name, r)
		}
		if err != nil {
			log.Fatalf("%s: %v", b.name, err)
		}
	}
}

// median returns the middle of some durations in milliseconds.
func median(ds []time.Duration) float64 {
	s := append([]time.Duration(nil), ds...)
	for i := range s {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return ms(s[len(s)/2])
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

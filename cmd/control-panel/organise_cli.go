package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/ziggybadans/control-panel/internal/config"
	"github.com/ziggybadans/control-panel/internal/organise"
)

// organiseCommand implements `control-panel organise ...`, the offline side
// of the Organise page. It never touches the pool.
//
//	control-panel organise validate plan.json [--config config.yaml]
func organiseCommand(args []string) int {
	usage := func() int {
		fmt.Fprintln(os.Stderr, "usage: control-panel organise validate <plan.json> [--config config.yaml]")
		return 2
	}
	if len(args) < 1 || args[0] != "validate" {
		return usage()
	}
	fs := flag.NewFlagSet("organise validate", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "check the plan against this config's root rules (protect/pin)")
	// Accept the flag before or after the file name.
	var files []string
	rest := args[1:]
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return usage()
		}
		rest = fs.Args()
		if len(rest) > 0 {
			files = append(files, rest[0])
			rest = rest[1:]
		}
	}
	if len(files) != 1 {
		return usage()
	}

	f, err := os.Open(files[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	plan, err := organise.Parse(f)
	f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	var rules *organise.Rules
	if *cfgPath != "" {
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		for _, r := range cfg.Organise.Roots {
			if r.Name == plan.Root {
				rules = &organise.Rules{Protect: r.Protect, Pin: r.Pin, Duplicates: r.Duplicates, Transient: r.Transient}
			}
		}
		if rules == nil {
			fmt.Fprintf(os.Stderr, "root %q isn't in %s (organise.roots)\n", plan.Root, *cfgPath)
			return 1
		}
	}

	warnings, verr := plan.Validate(rules)
	moves, gathers, rmdirs, companions := 0, 0, 0, 0
	var bytes int64
	for _, b := range plan.Batches {
		for _, op := range b.Ops {
			switch op.Kind {
			case organise.KindGather:
				gathers++
			case organise.KindRmdir:
				rmdirs++
			default:
				moves++
			}
			companions += len(op.With)
			for _, it := range op.Items() {
				switch {
				case it.Expect.Size != nil:
					bytes += *it.Expect.Size
				case it.Expect.Bytes != nil:
					bytes += *it.Expect.Bytes
				}
			}
		}
	}
	fmt.Printf("plan %q (%s) for root %q\n", plan.ID, plan.Title, plan.Root)
	fmt.Printf("  %d batches, %d moves, %d gathers, %d empty-folder removals, %d companions, %.1f GiB\n",
		len(plan.Batches), moves, gathers, rmdirs, companions, float64(bytes)/(1<<30))
	if rules == nil {
		fmt.Println("  (format only: pass --config to check the root's protect/pin rules too)")
	}
	for _, w := range warnings {
		fmt.Println("  warning:", w)
	}
	var ve *organise.ValidationError
	if errors.As(verr, &ve) {
		for _, p := range ve.Problems {
			fmt.Println("  problem:", p)
		}
		fmt.Printf("INVALID: %d problem(s)\n", len(ve.Problems))
		return 1
	}
	if verr != nil {
		fmt.Println("INVALID:", verr)
		return 1
	}
	fmt.Println("OK")
	return 0
}

// throttledNotify limits UI refresh events to four a second per plan, with
// a trailing event so the final state is always sent.
func throttledNotify(publish func(planID string)) func(planID string) {
	const gap = 250 * time.Millisecond
	var mu sync.Mutex
	last := map[string]time.Time{}
	pending := map[string]bool{}
	return func(id string) {
		mu.Lock()
		wait := gap - time.Since(last[id])
		if wait <= 0 {
			last[id] = time.Now()
			mu.Unlock()
			publish(id)
			return
		}
		if pending[id] {
			mu.Unlock()
			return
		}
		pending[id] = true
		mu.Unlock()
		time.AfterFunc(wait, func() {
			mu.Lock()
			pending[id] = false
			last[id] = time.Now()
			mu.Unlock()
			publish(id)
		})
	}
}

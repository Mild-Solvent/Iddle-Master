// Ropewalk lays several network links into one download.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/Mild-Solvent/Ropewalk/internal/engine"
	"github.com/Mild-Solvent/Ropewalk/internal/links"
	"github.com/Mild-Solvent/Ropewalk/internal/ui"
)

var version = "dev"

const usage = `Ropewalk %s: one download, every network you have.

  ropewalk                      open the window
  ropewalk links                list the networks it can use
  ropewalk get <url> [flags]    download from the command line

flags for get:
  -o <file>        save as this file
  -d <folder>      save into this folder (default: Downloads)
  -links "A,B"     only these adapters (names or IPs from 'ropewalk links')
  -c <n>           connections per network (default 2)
  -sha256 <hex>    check the file after download

It speeds up big downloads from servers that allow ranged requests (most
CDNs, Linux mirrors, game and driver installers). It does not speed up one
single stream such as a game session, a call or a video stream.
`

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		hideConsole()
		if err := ui.Serve(version, true); err != nil {
			fail(err)
		}
		return
	}
	switch args[0] {
	case "links":
		ls, err := links.List()
		if err != nil {
			fail(err)
		}
		if len(ls) == 0 {
			fmt.Println("No usable networks found.")
		}
		for _, l := range ls {
			fmt.Printf("  %-28s %s\n", l.Name, l.IP)
		}
	case "get":
		get(args[1:])
	case "window", "ui":
		if err := ui.Serve(version, len(args) < 2 || args[1] != "--no-open"); err != nil {
			fail(err)
		}
	case "version", "-v", "--version":
		fmt.Println("ropewalk", version)
	default:
		fmt.Printf(usage, version)
		if args[0] != "help" && args[0] != "-h" && args[0] != "--help" {
			os.Exit(2)
		}
	}
}

func get(args []string) {
	fs := flag.NewFlagSet("get", flag.ExitOnError)
	out := fs.String("o", "", "")
	dir := fs.String("d", ui.DefaultDir(), "")
	only := fs.String("links", "", "")
	conns := fs.Int("c", 2, "")
	sum := fs.String("sha256", "", "")
	// allow the URL before or after flags
	var url string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		url, args = args[0], args[1:]
	}
	fs.Parse(args)
	if url == "" {
		url = fs.Arg(0)
	}
	if url == "" {
		fmt.Printf(usage, version)
		os.Exit(2)
	}
	all, err := links.List()
	if err != nil {
		fail(err)
	}
	var want []string
	if *only != "" {
		want = strings.Split(*only, ",")
	}
	use, err := links.Select(all, want)
	if err != nil {
		fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	lastPrint := time.Time{}
	p, err := engine.Run(ctx, engine.Options{
		URL: url, OutFile: *out, OutDir: *dir, Links: use, ConnsPerLink: *conns, SHA256: *sum,
		OnUpdate: func(s engine.Snapshot) {
			if time.Since(lastPrint) < time.Second && !s.Finished {
				return
			}
			lastPrint = time.Now()
			pct := ""
			if s.Size > 0 {
				pct = fmt.Sprintf("%5.1f%%", float64(s.Done)*100/float64(s.Size))
			}
			var parts []string
			for _, l := range s.Links {
				parts = append(parts, fmt.Sprintf("%s %s", l.Name, rate(l.Speed)))
			}
			fmt.Printf("\r%s %s  [%s]   ", pct, rate(s.Speed), strings.Join(parts, " · "))
		},
	})
	fmt.Println()
	if err != nil {
		fail(err)
	}
	fmt.Println("Saved", p)
}

func rate(b float64) string {
	return fmt.Sprintf("%.1f Mb/s", b*8/1e6)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "ropewalk:", err)
	os.Exit(1)
}
